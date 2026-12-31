// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"
	"golang.org/x/sync/errgroup"

	"github.com/google/abfs/abfsrepo"
	"github.com/google/abfs/binding"
	"github.com/google/abfs/casgit"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/filesystem/dirsync"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/store/localcache"
	"github.com/google/abfs/workspaces"
)

var (
	errGitRepoRemoved = errors.New("git repo removed")
	errGitDirMismatch = errors.New("git-dir is not at expected hash")
)

func (c *casfs) handlePutGitRepo(w http.ResponseWriter, r *http.Request) {
	workTree := mux.Vars(r)["workdir"]
	workTree = path.Clean(workTree)
	workTree = strings.Trim(workTree, string(os.PathSeparator))

	var repo binding.GitRepo
	if err := json.NewDecoder(r.Body).Decode(&repo); err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	c.snapshotService.AddGitRepo(workTree, repo)
}

func (c *casfs) handleDeleteGitRepo(w http.ResponseWriter, r *http.Request) {
	workTree := mux.Vars(r)["workdir"]
	workTree = path.Clean(workTree)
	workTree = strings.Trim(workTree, string(os.PathSeparator))

	c.snapshotService.RemoveGitRepo(workTree)
}

func (c *casfs) handleGetSnapshot(w http.ResponseWriter, r *http.Request) {
	snapshot, err := c.snapshotService.Snapshot(r.Context())
	if err != nil {
		http.Error(w, "failed to generate the snapshot: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := json.NewEncoder(w).Encode(snapshot); err != nil {
		log.Printf("failed to encode snapshot response: %v", err)
	}
}

func (c *casfs) handlePutSnapshot(w http.ResponseWriter, r *http.Request) {
	var snapshot binding.Snapshot
	if err := json.NewDecoder(r.Body).Decode(&snapshot); err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := c.snapshotService.Restore(r.Context(), snapshot); err != nil {
		http.Error(w, "failed to restore the snapshot: "+err.Error(), http.StatusInternalServerError)
		return
	}
	c.triggerKeepAliveScan()
}

type indexSnapCache struct {
	indexMTime   time.Time
	headTreeHash entities.Hash
	snapHash     entities.Hash
	entries      int
}

type gitRepo struct {
	workDir          string
	gitDir           string
	objectsDir       string
	packsDir         string
	cachedGitDirHash entities.Hash
	cachedRefs       []entities.Hash
	cachedHeadTree   entities.Hash
	indexSnap        indexSnapCache
	// cachedGitSnap is the last GitSnap stored for this repo (nil if none).
	cachedGitSnap *binding.GitSnap
}

func (g *gitRepo) IndexPath(root string) string {
	return filepath.Join(root, g.gitDir, "index")
}

func (g *gitRepo) PacksDir(root string) string {
	if g.packsDir != "" {
		return g.packsDir
	}
	return path.Join(root, g.objectsDir, "pack")
}

type SnapshotService struct {
	mnt          filesystem.HTTPMount
	casfs        bindcas.CASFS
	store        entities.CASStore
	localCache   *localcache.LocalCache
	cacheman     *client.Client
	git          *casgit.CASGit
	mountPoint   string
	mountDetails *binding.MountDetails
	lock         sync.Mutex
	reposLock    sync.Mutex
	gitRepos     map[string]*gitRepo
}

func NewSnapshotService(casfs *casfs) *SnapshotService {
	return &SnapshotService{
		mnt:          casfs.mnt,
		casfs:        casfs.mnt.CASFS(),
		store:        casfs.store,
		localCache:   localCacheFromStore(casfs.store),
		cacheman:     casfs.cacheman,
		git:          casgit.New(casfs.store),
		mountPoint:   casfs.mountPoint,
		mountDetails: casfs.mountDetails,
		gitRepos:     make(map[string]*gitRepo),
	}
}

func (c *SnapshotService) AddGitRepo(workDir string, repo binding.GitRepo) {
	c.lock.Lock()
	defer c.lock.Unlock()

	r := &gitRepo{
		workDir:    workDir,
		gitDir:     repo.GitDir,
		objectsDir: repo.ObjectsDir,
		packsDir:   path.Join(c.mountPoint, repo.ObjectsDir, "pack"),
		indexSnap: indexSnapCache{
			indexMTime:   time.Now().Add(1 * time.Second),
			headTreeHash: repo.HeadTreeHash,
			snapHash:     binding.EmptyIndexSnapObject.Hash,
			entries:      0,
		},
	}

	c.reposLock.Lock()
	defer c.reposLock.Unlock()
	//TODO what if duplicate?
	c.gitRepos[workDir] = r
}

func (c *SnapshotService) RemoveGitRepo(workDir string) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.reposLock.Lock()
	defer c.reposLock.Unlock()
	delete(c.gitRepos, workDir)
}

func (c *SnapshotService) GetGitRepo(workDir string) (binding.GitRepo, bool) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.reposLock.Lock()
	defer c.reposLock.Unlock()

	repo, ok := c.gitRepos[workDir]
	if !ok {
		return binding.GitRepo{}, false
	}
	return binding.GitRepo{
		GitDir:     repo.gitDir,
		ObjectsDir: repo.objectsDir,
	}, true
}

func (c *SnapshotService) GetMountDetails() *binding.MountDetails {
	return c.mountDetails
}

// KeepAliveGitRepos returns a snapshot of registered git repository paths
// (relative to mountPoint) for keep-alive traversal.
func (c *SnapshotService) KeepAliveGitRepos() []keepAliveGitRepo {
	if c == nil {
		return nil
	}
	c.reposLock.Lock()
	defer c.reposLock.Unlock()
	repos := make([]keepAliveGitRepo, 0, len(c.gitRepos))
	for workDir, repo := range c.gitRepos {
		kr := keepAliveGitRepo{workDir: workDir}
		if repo != nil {
			kr.gitDir = repo.gitDir
			kr.objectsDir = repo.objectsDir
		}
		repos = append(repos, kr)
	}
	return repos
}

func (c *SnapshotService) Snapshot(ctx context.Context) (binding.Snapshot, error) {
	c.lock.Lock()
	defer c.lock.Unlock()

	return c.snapshot(ctx)
}

// HasLocalChanges reports whether any tracked directory hash (workspace root or
// any registered git repo's workdir, packs dir, or git-dir) or the set of
// tracked git repos differs from last. If last does not match the service's
// cached GitSnap state (for example a v1 snapshot or uncached repo), it returns
// true so callers fall back to a full Snapshot.
func (c *SnapshotService) HasLocalChanges(ctx context.Context, last binding.Snapshot) (bool, error) {
	c.lock.Lock()
	defer c.lock.Unlock()

	return c.hasLocalChanges(ctx, last)
}

type repoDirCheck struct {
	workDir             string
	gitDir              string
	packsDir            string
	expectedWorkDirHash entities.Hash
	expectedPacksHash   entities.Hash
	expectedGitDirHash  entities.Hash
}

func (c *SnapshotService) hasLocalChanges(ctx context.Context, last binding.Snapshot) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	root, err := c.casfs.Hash(c.mountPoint)
	if err != nil {
		return false, err
	}
	if root != last.Root {
		return true, nil
	}

	c.reposLock.Lock()
	if len(c.gitRepos) != len(last.GitRepos) {
		c.reposLock.Unlock()
		return true, nil
	}
	checks := make([]repoDirCheck, 0, len(last.GitRepos))
	for i, prev := range last.GitRepos {
		if i > 0 && prev.WorkDir <= last.GitRepos[i-1].WorkDir {
			c.reposLock.Unlock()
			return true, nil
		}
		r, ok := c.gitRepos[prev.WorkDir]
		if !ok || prev.GitSnap.IsZero() || r.cachedGitSnap == nil || r.cachedGitSnap.Hash != prev.GitSnap {
			c.reposLock.Unlock()
			return true, nil
		}
		checks = append(checks, repoDirCheck{
			workDir:             r.workDir,
			gitDir:              r.gitDir,
			packsDir:            r.PacksDir(c.mountPoint),
			expectedWorkDirHash: prev.WorkDirHash,
			expectedPacksHash:   r.cachedGitSnap.PacksHash,
			expectedGitDirHash:  r.cachedGitSnap.GitDirHash,
		})
	}
	c.reposLock.Unlock()

	if len(checks) == 0 {
		return false, nil
	}

	var changed atomic.Bool
	var nextIdx atomic.Int64
	numWorkers := min(runtime.NumCPU(), len(checks))
	grp, grpCtx := errgroup.WithContext(ctx)
	for range numWorkers {
		grp.Go(func() error {
			for {
				if changed.Load() || grpCtx.Err() != nil {
					return nil
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(checks) {
					return nil
				}
				repoChanged, err := c.gitRepoDirChanged(&checks[i])
				if err != nil {
					return err
				}
				if repoChanged {
					changed.Store(true)
					return nil
				}
			}
		})
	}
	if err := grp.Wait(); err != nil {
		return false, err
	}
	if changed.Load() {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, nil
}

func (c *SnapshotService) gitRepoDirChanged(chk *repoDirCheck) (bool, error) {
	workDirHash, err := c.casfs.Hash(chk.workDir)
	if err != nil {
		if entities.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	if workDirHash != chk.expectedWorkDirHash {
		return true, nil
	}

	packsHash, err := c.casfs.Hash(chk.packsDir)
	if err != nil {
		if entities.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	if packsHash != chk.expectedPacksHash {
		return true, nil
	}

	gitDirHash, err := c.casfs.Hash(chk.gitDir)
	if err != nil {
		if entities.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	if gitDirHash != chk.expectedGitDirHash {
		return true, nil
	}

	return false, nil
}

func (c *SnapshotService) Restore(ctx context.Context, snapshot binding.Snapshot) error {
	c.lock.Lock()
	defer c.lock.Unlock()

	return c.restore(ctx, snapshot)
}

// UpgradeSnapshot converts the v1 git repos of snapshot (git state inline) to
// v2 (git state in a stored GitSnap object). The refs of a v1 repo are read
// from its git-dir, so the git-dir must currently be at the snapshot's
// git-dir hash, e.g. right after restoring or snapshotting the workspace.
func (c *SnapshotService) UpgradeSnapshot(ctx context.Context, snapshot binding.Snapshot) (binding.Snapshot, error) {
	c.lock.Lock()
	defer c.lock.Unlock()

	upgraded := binding.Snapshot{
		Root:      snapshot.Root,
		GitRepos:  make([]binding.GitRepoSnapshot, 0, len(snapshot.GitRepos)),
		Conflicts: snapshot.Conflicts,
	}
	for _, p := range snapshot.GitRepos {
		if !p.GitSnap.IsZero() {
			upgraded.GitRepos = append(upgraded.GitRepos, p)
			continue
		}

		gitSnap, err := p.ResolveGitSnap(ctx, c.store)
		if err != nil {
			return binding.Snapshot{}, err
		}

		c.reposLock.Lock()
		r, ok := c.gitRepos[p.WorkDir]
		c.reposLock.Unlock()
		if !ok || r.cachedGitDirHash != gitSnap.GitDirHash {
			return binding.Snapshot{}, fmt.Errorf("cannot upgrade snapshot of %s: %w (%s)", p.WorkDir, errGitDirMismatch, gitSnap.GitDirHash)
		}
		gitSnap.Refs = r.cachedRefs

		gitSnap, err = c.ensureGitSnap(ctx, r, gitSnap)
		if err != nil {
			return binding.Snapshot{}, err
		}

		upgraded.GitRepos = append(upgraded.GitRepos, binding.GitRepoSnapshot{
			WorkDir:     p.WorkDir,
			WorkDirHash: p.WorkDirHash,
			GitSnap:     gitSnap.Hash,
		})
	}
	return upgraded, nil
}

func (c *SnapshotService) ensureGitSnap(ctx context.Context, r *gitRepo, gitSnap *binding.GitSnap) (*binding.GitSnap, error) {
	if r.cachedGitSnap == nil || !r.cachedGitSnap.SameState(gitSnap) ||
		(c.localCache != nil && !c.hasLocalObject(ctx, r.cachedGitSnap.Hash)) {
		encoded, err := gitSnap.EncodeBytes()
		if err != nil {
			return nil, fmt.Errorf("failed to encode git snap for repo %s: %w", r.workDir, err)
		}
		if err := c.store.PutObject(ctx, gitSnap.Hash, encoded); err != nil {
			return nil, fmt.Errorf("failed to store git snap for repo %s: %w", r.workDir, err)
		}
		r.cachedGitSnap = gitSnap
	}
	return r.cachedGitSnap, nil
}

func (c *SnapshotService) snapshot(ctx context.Context) (binding.Snapshot, error) {
	var snapshot binding.Snapshot

	c.reposLock.Lock()
	repos := make([]*gitRepo, 0, len(c.gitRepos))
	for _, repo := range c.gitRepos {
		repos = append(repos, repo)
	}
	c.reposLock.Unlock()

	var lock sync.Mutex
	var removedRepos []string
	snapshot.GitRepos = make([]binding.GitRepoSnapshot, 0, len(repos))
	grp, _ := errgroup.WithContext(ctx)
	grp.SetLimit(runtime.NumCPU())
	grp.Go(func() error {
		root, err := c.casfs.Hash(c.mountPoint)
		if err != nil {
			return err
		}
		snapshot.Root = root
		return nil
	})
	for _, repo := range repos {
		grp.Go(func() error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			repoSnap, err := c.snapshotGitRepo(ctx, repo)
			if err != nil {
				if errors.Is(err, errGitRepoRemoved) {
					lock.Lock()
					removedRepos = append(removedRepos, repo.workDir)
					lock.Unlock()
					return nil
				}
				return err
			}
			lock.Lock()
			defer lock.Unlock()
			snapshot.GitRepos = append(snapshot.GitRepos, repoSnap)
			return nil
		})
	}
	if err := grp.Wait(); err != nil {
		return binding.Snapshot{}, err
	}
	if len(removedRepos) > 0 {
		c.reposLock.Lock()
		for _, workDir := range removedRepos {
			delete(c.gitRepos, workDir)
		}
		c.reposLock.Unlock()
	}

	sort.Slice(snapshot.GitRepos, func(i, j int) bool {
		return snapshot.GitRepos[i].WorkDir < snapshot.GitRepos[j].WorkDir
	})

	return snapshot, nil
}

func (c *SnapshotService) snapshotGitRepo(ctx context.Context, gitRepo *gitRepo) (binding.GitRepoSnapshot, error) {
	workDirHash, err := c.casfs.Hash(gitRepo.workDir)
	if err != nil {
		if entities.IsNotExist(err) {
			return binding.GitRepoSnapshot{}, errGitRepoRemoved
		}
		return binding.GitRepoSnapshot{}, err
	}

	packs, err := c.casfs.Hash(gitRepo.PacksDir(c.mountPoint))
	if err != nil {
		if entities.IsNotExist(err) {
			return binding.GitRepoSnapshot{}, errGitRepoRemoved
		}
		return binding.GitRepoSnapshot{}, err
	}

	indexPath := gitRepo.IndexPath(c.mountPoint)

	// Ensure index is excluded (git can rewrite the file which clears the exclusiona flag)
	if isExcluded, err := bindcas.Excluded(indexPath); err != nil {
		if !entities.IsNotExist(err) {
			return binding.GitRepoSnapshot{}, err
		}
	} else if !isExcluded {
		if err := bindcas.SetExcluded(indexPath, true); err != nil && !entities.IsNotExist(err) {
			return binding.GitRepoSnapshot{}, err
		}
	}
	gitDirHash, err := c.casfs.Hash(gitRepo.gitDir)
	if err != nil {
		if entities.IsNotExist(err) {
			return binding.GitRepoSnapshot{}, errGitRepoRemoved
		}
		return binding.GitRepoSnapshot{}, err
	}
	if gitDirHash != gitRepo.cachedGitDirHash {
		headTreeHash, err := c.resolveHeadTree(ctx, gitRepo)
		if err != nil {
			return binding.GitRepoSnapshot{}, err
		}
		refs, err := c.snapRefs(gitRepo)
		if err != nil {
			return binding.GitRepoSnapshot{}, err
		}
		gitRepo.cachedHeadTree = headTreeHash
		gitRepo.cachedGitDirHash = gitDirHash
		gitRepo.cachedRefs = refs
	}

	indexSnapHash, err := c.SnapIndex(ctx, gitRepo)
	if err != nil {
		return binding.GitRepoSnapshot{}, fmt.Errorf("failed to snap index for repo %s: %w", gitRepo.workDir, err)
	}

	gitSnap := &binding.GitSnap{
		Version:    binding.CurrentGitSnapVersion,
		GitDir:     replaceWorkDir(gitRepo.gitDir, gitRepo.workDir),
		ObjectsDir: replaceWorkDir(gitRepo.objectsDir, gitRepo.workDir),
		PacksHash:  packs,
		IndexHash:  indexSnapHash,
		GitDirHash: gitRepo.cachedGitDirHash,
		Refs:       gitRepo.cachedRefs,
	}
	gitSnap, err = c.ensureGitSnap(ctx, gitRepo, gitSnap)
	if err != nil {
		return binding.GitRepoSnapshot{}, err
	}

	snapshot := binding.GitRepoSnapshot{
		WorkDir:     gitRepo.workDir,
		WorkDirHash: workDirHash,
		GitSnap:     gitSnap.Hash,
	}
	return snapshot, nil
}

// snapRefs returns the sorted, de-duplicated object hashes pointed to by HEAD,
// loose refs and packed-refs of the repo's git-dir.
func (c *SnapshotService) snapRefs(gitRepo *gitRepo) ([]entities.Hash, error) {
	gitDirAbs := path.Join(c.mountPoint, gitRepo.gitDir)
	allRefs, err := c.git.ReadRefs(gitDirAbs, nil)
	if err != nil {
		return nil, fmt.Errorf("error reading refs of %q: %w", gitRepo.gitDir, err)
	}

	refs := make([]entities.Hash, 0, len(allRefs)+1)
	if headHash, err := resolveHead(gitDirAbs); err == nil && !headHash.IsZero() {
		refs = append(refs, headHash)
	} else if err != nil && !entities.IsNotExist(err) {
		return nil, fmt.Errorf("error reading HEAD of %q: %w", gitRepo.gitDir, err)
	}

	for _, refContent := range allRefs {
		h, err := resolveRef(gitDirAbs, refContent)
		if err != nil {
			if entities.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("error resolving ref in %q: %w", gitRepo.gitDir, err)
		}
		if !h.IsZero() {
			refs = append(refs, h)
		}
	}

	slices.SortFunc(refs, func(a, b entities.Hash) int {
		return bytes.Compare(a[:], b[:])
	})
	return slices.Compact(refs), nil
}

func replaceWorkDir(dir, workDir string) string {
	if strings.HasPrefix(dir, workDir) {
		return strings.Replace(dir, workDir, "{workdir}", 1)
	}
	return strings.Replace(dir, "/"+workDir, "/{workdir}", 1)
}

func (c *SnapshotService) syncDir(ctx context.Context, dir string, targetHash entities.Hash) error {
	dir = path.Join(c.mountPoint, dir)

	curHash, err := bindcas.Hash(dir)
	if err != nil {
		return err
	}
	if curHash == entities.EmptyDirHash {
		if err := bindcas.SetHash(dir, targetHash); err != nil {
			return err
		}
	} else {
		if err := dirsync.DirSync(ctx, c.store, dir, curHash, targetHash); err != nil {
			return err
		}
	}
	afterHash, err := bindcas.Hash(dir)
	if err != nil {
		return err
	}
	if targetHash != afterHash {
		log.Printf("synced path %s from %s to %s, but got %s after sync", dir, curHash, targetHash, afterHash)
	}
	return nil
}

func (c *SnapshotService) syncWorkDir(ctx context.Context, dir string, deepTree *gitobjects.DeepTreeObject) error {
	hash, err := c.casfs.Hash(dir)
	if err != nil {
		return err
	}
	if hash == entities.EmptyDirHash {
		return c.casfs.SetDeepTree(dir, deepTree.Hash)
	}
	return c.syncDir(ctx, dir, deepTree.Entries[0].Hash)
}

func (c *SnapshotService) deepTreeForTree(ctx context.Context, treeHash entities.Hash) (*gitobjects.DeepTreeObject, error) {
	req := &binding.DeepTreeRequest{
		Version: binding.CurrentDeepTreeRequestVersion,
		Tree:    treeHash,
	}
	if err := req.Encode(); err != nil {
		return nil, err
	}
	for i := range 2 {
		if i == 1 {
			if err := c.store.RefreshMapResults(ctx, req.Hash); err != nil {
				return nil, err
			}
		}
		if res, err := c.store.MapResults(ctx, req.Hash); err != nil {
			return nil, err
		} else {
			for _, h := range res {
				dt, err := binding.FetchObject[gitobjects.DeepTreeObject](ctx, c.store, h)
				if err == nil {
					return dt, nil
				}
				if !entities.IsNotExist(err) {
					return nil, err
				}
			}
		}
	}
	return nil, entities.NotExistErrf("no deeptree found for %s", treeHash)
}

func (c *SnapshotService) restore(ctx context.Context, snapshot binding.Snapshot) error {
	progress := abfsrepo.NewProgress("Restore:", len(snapshot.GitRepos)+1)
	defer progress.Stop()

	targetWorkDirs := make(map[string]struct{}, len(snapshot.GitRepos))
	for _, p := range snapshot.GitRepos {
		targetWorkDirs[p.WorkDir] = struct{}{}
	}

	c.reposLock.Lock()
	var removedRepos []*gitRepo
	for workDir, r := range c.gitRepos {
		if _, ok := targetWorkDirs[workDir]; !ok {
			removedRepos = append(removedRepos, r)
			delete(c.gitRepos, workDir)
		}
	}
	c.reposLock.Unlock()

	if len(removedRepos) > 0 {
		targetObjDirs := make(map[string]struct{}, len(snapshot.GitRepos))
		for _, p := range snapshot.GitRepos {
			gitSnap, err := p.ResolveGitSnap(ctx, c.store)
			if err != nil {
				return err
			}
			objectsDir := strings.Replace(gitSnap.ObjectsDir, "{workdir}", p.WorkDir, 1)
			targetObjDirs[filepath.Clean(objectsDir)] = struct{}{}
		}
		for _, r := range removedRepos {
			_ = os.RemoveAll(filepath.Join(c.mountPoint, r.workDir))
			_ = os.RemoveAll(filepath.Join(c.mountPoint, r.gitDir))
			if _, ok := targetObjDirs[filepath.Clean(r.objectsDir)]; !ok {
				_ = os.RemoveAll(filepath.Join(c.mountPoint, r.objectsDir))
			}
		}
	}

	progress.StartTask("root")
	err := c.syncDir(ctx, ".", snapshot.Root)
	progress.EndTask("root", err == nil)
	if err != nil {
		return fmt.Errorf("failed to sync workspace: %w", err)
	}

	grp, ctx := errgroup.WithContext(ctx)
	grp.SetLimit(runtime.NumCPU())
	for _, p := range snapshot.GitRepos {
		grp.Go(func() (retErr error) {
			progress.StartTask(p.WorkDir)
			defer func() {
				progress.EndTask(p.WorkDir, retErr == nil)
			}()

			gitSnap, err := p.ResolveGitSnap(ctx, c.store)
			if err != nil {
				return err
			}

			gitDir := strings.Replace(gitSnap.GitDir, "{workdir}", p.WorkDir, 1)
			objectsDir := strings.Replace(gitSnap.ObjectsDir, "{workdir}", p.WorkDir, 1)

			c.reposLock.Lock()
			r, gitExists := c.gitRepos[p.WorkDir]
			c.reposLock.Unlock()

			if !gitExists {
				r = &gitRepo{
					workDir:    p.WorkDir,
					gitDir:     gitDir,
					objectsDir: objectsDir,
					packsDir:   path.Join(c.mountPoint, objectsDir, "pack"),
				}
			}

			//TODO check if git-dir or objectsDir have changed

			if !gitExists {
				if err := workspaces.SetupEmptyGitRepos(c.casfs, c.mountPoint, p.WorkDir, gitDir, objectsDir); err != nil {
					return fmt.Errorf("failed to setup empty git repo for %s: %w", p.WorkDir, err)
				}
			}

			deeptree, err := binding.DeepTreeForTree(ctx, p.WorkDirHash, c.store)
			if err != nil {
				return err
			}
			if err := c.syncWorkDir(ctx, p.WorkDir, deeptree); err != nil {
				return fmt.Errorf("failed to sync git workdir %s: %w", p.WorkDir, err)
			}

			if c.mountDetails.Config.GitPrefetchSymlinks {
				if err := binding.PrefetchSymlinks(ctx, deeptree, c.store, c.cacheman); err != nil {
					log.Printf("Failed to prefetch symlinks for %s: %v", p.WorkDir, err)
				}
			}
			gitDirHash := gitSnap.GitDirHash
			if err := c.syncDir(ctx, gitDir, gitDirHash); err != nil {
				return fmt.Errorf("failed to sync git-dir %s: %w", gitDir, err)
			}
			_ = os.Remove(filepath.Join(gitDir, "index.lock"))

			packsDir := path.Join(objectsDir, "pack")
			if err := c.syncDir(ctx, packsDir, gitSnap.PacksHash); err != nil {
				return fmt.Errorf("failed to sync git pack dir %s: %w", packsDir, err)
			}

			if err := c.touchIndices(packsDir); err != nil {
				return fmt.Errorf("failed to touch indices for repo %s: %w", p.WorkDir, err)
			}

			if c.mountDetails.Config.GitPrefetchIndices {
				if err := binding.PrefetchDirs([]string{filepath.Join(packsDir, "*.idx")}, c.cacheman, binding.ContentPrefetchPriority); err != nil {
					log.Printf("Content prefetch failed: %v", err)
				}
			}

			if gitDirHash != r.cachedGitDirHash {
				headTreeHash, err := c.resolveHeadTree(ctx, r)
				if err != nil {
					return err
				}
				refs := gitSnap.Refs
				// Snapshots created before GitSnap existed have no refs; compute
				// them from the restored git-dir.
				if gitSnap.Hash.IsZero() {
					refs, err = c.snapRefs(r)
					if err != nil {
						return err
					}
				}
				r.cachedHeadTree = headTreeHash
				r.cachedGitDirHash = gitDirHash
				r.cachedRefs = refs
			}

			if c.mnt != nil && !r.cachedHeadTree.IsZero() {
				if err := c.mnt.LoadTreeDigestMap(ctx, r.cachedHeadTree); err != nil {
					log.Printf("cannot load digest map for project %s (tree=%s): %v", p.WorkDir, r.cachedHeadTree, err)
				}
			}

			if err := c.RestoreIndex(ctx, gitSnap.IndexHash, r); err != nil {
				return fmt.Errorf("failed to restore staging index for %s: %w", p.WorkDir, err)
			}

			if !gitSnap.Hash.IsZero() {
				// Already in the store; avoid re-putting it on the next snapshot.
				r.cachedGitSnap = gitSnap
			}

			c.reposLock.Lock()
			c.gitRepos[p.WorkDir] = r
			c.reposLock.Unlock()

			return nil
		})
	}

	if err := grp.Wait(); err != nil {
		return err
	}

	return nil
}

func (c *SnapshotService) touchIndices(packsPath string) (retErr error) {
	d, err := os.Open(packsPath)
	if err != nil {
		return err
	}
	defer entities.CloseErrCheck(d, &retErr)

	names, err := d.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		var ts int64
		var packType, id string

		_, _ = fmt.Sscanf(name, "%d-%s-%s", &ts, &packType, &id)
		if ts == 0 {
			continue
		}

		mtime := time.Unix(ts, 0)

		if err := os.Chtimes(path.Join(packsPath, name), mtime, mtime); err != nil {
			return err
		}
	}
	return nil
}
