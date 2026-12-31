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

package ninjago

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/ninja-go/build"
	"github.com/google/ninja-go/graph"
	"github.com/google/ninja-go/ninja"
	"github.com/google/ninja-go/xxmap"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func createTestBackendWithGraph(t *testing.T) (*ABFSBackend, *graph.Graph) {
	t.Helper()
	g := &graph.Graph{
		Targets: xxmap.NewStringMap[*graph.Node](),
		Nodes:   xxmap.NewObjectsSet[graph.Node](),
		Files:   xxmap.NewStringsSet(),
		Goals:   xxmap.NewObjectsSet[graph.Node](),
	}
	b := NewABFSBackend()
	b.graph = g
	b.config = &Configuration{}
	b.outDir = "out"
	b.matchFiles = newMatchFiles(b.outDir)

	b.hashes.Put("src/main.cpp", &HashStat{
		Hash: entities.Hash{1},
		Mode: entities.FileModeRegular,
		Size: 100,
	})
	b.hashes.Put("toolchain/bin/clang", &HashStat{
		Hash: entities.Hash{2},
		Mode: entities.FileModeExecutable,
		Size: 5000,
	})
	b.hashes.Put("toolchain/lib/libc++.so", &HashStat{
		Hash: entities.Hash{3},
		Mode: entities.FileModeRegular,
		Size: 3000,
	})
	b.hashes.Put("toolchain/include/stdio.h", &HashStat{
		Hash: entities.Hash{4},
		Mode: entities.FileModeRegular,
		Size: 200,
	})

	return b, g
}

func TestAddInputDiamondPhonyDAG(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	b.hashes.Put("leaf.txt", &HashStat{
		Hash: entities.Hash{1},
		Mode: entities.FileModeRegular,
		Size: 42,
	})

	phonyRule := &ninja.Rule{Name: "phony"}
	addPhony := func(name string, deps ...string) {
		n := &graph.Node{
			Targets: []string{name},
			Build: &ninja.Build{
				RuleName: "phony",
				Rule:     phonyRule,
				Inputs:   deps,
			},
		}
		g.Targets.Put(name, n)
		g.Nodes.Put(n)
	}

	// Build a 60-level diamond phony DAG (2^60 paths without phony memoization).
	const depth = 60
	prevA := "leaf_phony_a"
	prevB := "leaf_phony_b"
	addPhony(prevA, "leaf.txt")
	addPhony(prevB, "leaf.txt")

	for i := range depth {
		nextA := fmt.Sprintf("phony_%d_a", i)
		nextB := fmt.Sprintf("phony_%d_b", i)
		addPhony(nextA, prevA, prevB)
		addPhony(nextB, prevA, prevB)
		prevA = nextA
		prevB = nextB
	}
	addPhony("root_phony", prevA, prevB)

	var inputPatch entities.Patch
	var orderOnly []string
	inputSet := make(map[string]struct{})

	err := b.addInput("root_phony", false, &inputPatch, inputSet, &orderOnly)
	require.NoError(t, err)
	require.Len(t, inputPatch, 1)
	require.Equal(t, "leaf.txt", inputPatch[0].Path)
	require.Equal(t, entities.Hash{1}, inputPatch[0].Hash)
}

func TestAddInputOrderOnlyDoesNotShadowRegular(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	b.hashes.Put("shared.txt", &HashStat{
		Hash: entities.Hash{2},
		Mode: entities.FileModeRegular,
		Size: 100,
	})

	phonyRule := &ninja.Rule{Name: "phony"}
	// p1 reaches shared_phony via OrderOnlyInputs; p2 reaches shared_phony via regular Inputs.
	for _, n := range []*graph.Node{
		{
			Targets: []string{"shared_phony"},
			Build:   &ninja.Build{RuleName: "phony", Rule: phonyRule, Inputs: []string{"shared.txt"}},
		},
		{
			Targets: []string{"p1"},
			Build:   &ninja.Build{RuleName: "phony", Rule: phonyRule, OrderOnlyInputs: []string{"shared_phony", "order_only.txt"}},
		},
		{
			Targets: []string{"p2"},
			Build:   &ninja.Build{RuleName: "phony", Rule: phonyRule, Inputs: []string{"shared_phony"}},
		},
	} {
		g.Targets.Put(n.Targets[0], n)
		g.Nodes.Put(n)
	}

	var inputPatch entities.Patch
	var orderOnly []string
	inputSet := make(map[string]struct{})

	for _, in := range []string{"p1", "p2"} {
		require.NoError(t, b.addInput(in, false, &inputPatch, inputSet, &orderOnly))
	}
	for _, in := range orderOnly {
		require.NoError(t, b.addInput(in, true, &inputPatch, inputSet, nil))
	}

	require.Len(t, inputPatch, 2)
	require.Equal(t, "shared.txt", inputPatch[0].Path)
	require.Equal(t, entities.Hash{2}, inputPatch[0].Hash)
	require.False(t, inputPatch[0].State.IsOrderOnly())
	require.Equal(t, "order_only.txt", inputPatch[1].Path)
	require.True(t, inputPatch[1].State.IsOrderOnly())
}

func TestPhonyInputsCaching(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	clangPhonyNode := &graph.Node{
		Targets: []string{"clang_phony"},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"toolchain/bin/clang", "toolchain/lib/libc++.so"},
		},
	}
	g.Targets.Put("clang_phony", clangPhonyNode)
	g.Nodes.Put(clangPhonyNode)

	cp1, err := b.getOrBuildPhonyInputs("clang_phony", clangPhonyNode, false)
	require.NoError(t, err)
	require.Len(t, cp1.entries, 2)
	require.Equal(t, "toolchain/bin/clang", cp1.entries[0].Path)
	require.Equal(t, "toolchain/lib/libc++.so", cp1.entries[1].Path)

	cached := b.phonyInputs.Get("clang_phony")
	require.NotNil(t, cached)
	require.Same(t, cp1, cached)

	cp2, err := b.getOrBuildPhonyInputs("clang_phony", clangPhonyNode, false)
	require.NoError(t, err)
	require.Same(t, cp1, cp2)
}

func TestNestedPhonyInputsCaching(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	headersPhonyNode := &graph.Node{
		Targets: []string{"headers_phony"},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"toolchain/include/stdio.h"},
		},
	}
	g.Targets.Put("headers_phony", headersPhonyNode)
	g.Nodes.Put(headersPhonyNode)

	toolchainPhonyNode := &graph.Node{
		Targets: []string{"toolchain_phony"},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"toolchain/bin/clang", "headers_phony"},
		},
	}
	g.Targets.Put("toolchain_phony", toolchainPhonyNode)
	g.Nodes.Put(toolchainPhonyNode)

	childCP, err := b.getOrBuildPhonyInputs("headers_phony", headersPhonyNode, false)
	require.NoError(t, err)
	require.Len(t, childCP.entries, 1)

	parentCP, err := b.getOrBuildPhonyInputs("toolchain_phony", toolchainPhonyNode, false)
	require.NoError(t, err)
	require.Len(t, parentCP.entries, 2)
	require.Equal(t, "toolchain/bin/clang", parentCP.entries[0].Path)
	require.Same(t, childCP.entries[0], parentCP.entries[1])
}

func TestOrderOnlyPhonyNonExistentTargetDoesNotFail(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	// "non_existent_stamp" is NOT in b.hashes and does NOT exist on disk.
	ooPhonyNode := &graph.Node{
		Targets: []string{"oo_phony"},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"non_existent_stamp"},
		},
	}
	g.Targets.Put("oo_phony", ooPhonyNode)
	g.Nodes.Put(ooPhonyNode)

	var inputPatch entities.Patch
	inputSet := make(map[string]struct{})
	err := b.addInput("oo_phony", true, &inputPatch, inputSet, nil)
	require.NoError(t, err)
	require.Len(t, inputPatch, 1)
	require.Equal(t, "non_existent_stamp", inputPatch[0].Path)
	require.Equal(t, entities.PatchEntryStateOrderOnly, inputPatch[0].State)
	require.True(t, inputPatch[0].Hash.IsZero())

	// Second step reuses the exact same Flyweight *PatchEntry pointer.
	var inputPatch2 entities.Patch
	err = b.addInput("oo_phony", true, &inputPatch2, make(map[string]struct{}), nil)
	require.NoError(t, err)
	require.Len(t, inputPatch2, 1)
	require.Same(t, inputPatch[0], inputPatch2[0])
}

func TestPhonyInputsUpdatedHashStat(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	b.hashes.Put("out/gen.txt", &HashStat{
		Hash: entities.Hash{10},
		Mode: entities.FileModeRegular,
		Size: 100,
	})

	genPhony := &graph.Node{
		Targets: []string{"gen_phony"},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"out/gen.txt"},
		},
	}
	g.Targets.Put("gen_phony", genPhony)
	g.Nodes.Put(genPhony)

	var patch1 entities.Patch
	var oo1 []string
	require.NoError(t, b.addInput("gen_phony", false, &patch1, make(map[string]struct{}), &oo1))
	require.Len(t, patch1, 1)
	require.Equal(t, entities.Hash{10}, patch1[0].Hash)
	require.Equal(t, int64(100), patch1[0].Size)

	// Simulate mid-build update to c.hashes for "out/gen.txt".
	b.hashes.Put("out/gen.txt", &HashStat{
		Hash: entities.Hash{20},
		Mode: entities.FileModeRegular,
		Size: 250,
	})

	var patch2 entities.Patch
	var oo2 []string
	require.NoError(t, b.addInput("gen_phony", false, &patch2, make(map[string]struct{}), &oo2))
	require.Len(t, patch2, 1)
	require.Equal(t, entities.Hash{20}, patch2[0].Hash)
	require.Equal(t, int64(250), patch2[0].Size)

	// Simulate deletion in c.hashes.
	b.hashes.Put("out/gen.txt", notExistsStat)
	var patch3 entities.Patch
	err := b.addInput("gen_phony", false, &patch3, make(map[string]struct{}), nil)
	require.True(t, entities.IsNotExist(err))
}

func TestAddInputOrderOnlyAsRegularInput(t *testing.T) {
	b, g := createTestBackendWithGraph(t)
	b.config.OrderOnlyAsRegularInput = true

	clangPhonyNode := &graph.Node{
		Targets: []string{"clang_phony"},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"toolchain/bin/clang"},
		},
	}
	g.Targets.Put("clang_phony", clangPhonyNode)
	g.Nodes.Put(clangPhonyNode)

	var inputPatch entities.Patch
	err := b.addInput("clang_phony", true, &inputPatch, make(map[string]struct{}), nil)
	require.NoError(t, err)
	require.Len(t, inputPatch, 1)
	require.Equal(t, "toolchain/bin/clang", inputPatch[0].Path)
	require.Equal(t, entities.PatchEntryStateOrderOnly, inputPatch[0].State)
	require.Equal(t, entities.Hash{2}, inputPatch[0].Hash)
	require.Equal(t, int64(5000), inputPatch[0].Size)
	require.Equal(t, entities.FileModeExecutable, inputPatch[0].Mode)
}

func TestCycleDetectionInPhonyRules(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	phonyANode := &graph.Node{
		Targets: []string{"phonyA"},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"phonyB"},
		},
	}
	phonyBNode := &graph.Node{
		Targets: []string{"phonyB"},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"phonyA"},
		},
	}
	g.Targets.Put("phonyA", phonyANode)
	g.Targets.Put("phonyB", phonyBNode)
	g.Nodes.Put(phonyANode)
	g.Nodes.Put(phonyBNode)

	_, err := b.getOrBuildPhonyInputs("phonyA", phonyANode, false)
	require.ErrorIs(t, err, ErrPhonyCycle)
}

func TestMissingLeafFileErrorAndNoPollution(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	brokenPhonyNode := &graph.Node{
		Targets: []string{"broken_phony"},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"missing/file.txt"},
		},
	}
	g.Targets.Put("broken_phony", brokenPhonyNode)
	g.Nodes.Put(brokenPhonyNode)

	_, err := b.getOrBuildPhonyInputs("broken_phony", brokenPhonyNode, false)
	require.True(t, entities.IsNotExist(err))
	require.Nil(t, b.phonyInputs.Get("broken_phony"))
}

func TestConcurrentPhonyExpansion(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	clangPhonyNode := &graph.Node{
		Targets: []string{"clang_phony"},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"toolchain/bin/clang", "toolchain/lib/libc++.so", "toolchain/include/stdio.h"},
		},
	}
	g.Targets.Put("clang_phony", clangPhonyNode)
	g.Nodes.Put(clangPhonyNode)

	const goroutines = 50
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := range goroutines {
		go func(idx int) {
			defer wg.Done()
			var inputPatch entities.Patch
			var orderOnly []string
			inputSet := make(map[string]struct{})

			isOrderOnly := (idx%2 == 1)
			if err := b.addInput("clang_phony", isOrderOnly, &inputPatch, inputSet, &orderOnly); err != nil {
				t.Errorf("addInput(clang_phony, isOrderOnly=%v) error = %v, want nil", isOrderOnly, err)
				return
			}
			if got, want := len(inputPatch), 3; got != want {
				t.Errorf("addInput(clang_phony, isOrderOnly=%v) len(inputPatch) = %d, want %d", isOrderOnly, got, want)
				return
			}

			for _, ent := range inputPatch {
				if isOrderOnly && ent.State != entities.PatchEntryStateOrderOnly {
					t.Errorf("addInput(clang_phony, isOrderOnly=true) ent.State = %v, want %v", ent.State, entities.PatchEntryStateOrderOnly)
				} else if !isOrderOnly && ent.State == entities.PatchEntryStateOrderOnly {
					t.Errorf("addInput(clang_phony, isOrderOnly=false) ent.State unexpectedly PatchEntryStateOrderOnly")
				}
			}
		}(i)
	}

	wg.Wait()
}

func TestApplyIfCachedRecordsFailedStepOnToEvalRequestError(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	nb := &ninja.Build{
		RuleName: "cxx",
		Rule:     &ninja.Rule{Name: "cxx", Command: "clang -c missing/source.cpp -o out/target.o"},
		Inputs:   []string{"missing/source.cpp"},
	}
	nb.Scope = (*ninja.NinjaScope)(nil).NewNinjaScope().NewBuildScope(nb)
	node := &graph.Node{
		Targets: []string{"out/target.o"},
		Build:   nb,
	}
	g.Targets.Put("out/target.o", node)
	g.Nodes.Put(node)

	step := &build.Step{Node: node}
	step.LoadCommand()
	cached, err := b.ApplyIfCached(step)
	require.Error(t, err)
	require.False(t, cached)
	require.Len(t, b.faileds, 1)
	require.Equal(t, []string{"out/target.o"}, b.faileds[0].step.Node.Targets)
	require.ErrorIs(t, b.faileds[0].err, err)
	require.Contains(t, b.faileds[0].err.Error(), "PRE-EXEC: ")
}

func TestCollectInitialHashesSkipsPhonyTargets(t *testing.T) {
	b, g := createTestBackendWithGraph(t)

	// Construct target name exceeding NAME_MAX (255 bytes).
	longPhonyName := strings.Repeat("external-cronet-tot-deep-nested-submodule-transitive-deps-", 6) + "meta_lic.transitive_deps"
	require.Greater(t, len(longPhonyName), 255)

	phonyNode := &graph.Node{
		Targets: []string{longPhonyName},
		Build: &ninja.Build{
			RuleName: "phony",
			Rule:     &ninja.Rule{Name: "phony"},
			Inputs:   []string{"some/input"},
		},
	}
	g.Targets.Put(longPhonyName, phonyNode)
	g.Nodes.Put(phonyNode)

	phonyOutputName := longPhonyName + ".phony_output"
	phonyOutputNode := &graph.Node{
		Targets: []string{phonyOutputName},
		Build: &ninja.Build{
			RuleName: "custom_phony_output",
			Rule:     &ninja.Rule{Name: "custom_phony_output", PhonyOutput: "true"},
			Inputs:   []string{"some/input"},
		},
	}
	g.Targets.Put(phonyOutputName, phonyOutputNode)
	g.Nodes.Put(phonyOutputNode)

	b.startHashFetchers()
	err := b.collectInitialHashes()
	require.NoError(t, err)
	require.Nil(t, b.hashes.Get(longPhonyName))
	require.Nil(t, b.hashes.Get(phonyOutputName))
}

func TestIgnoreMatchTempPath(t *testing.T) {
	b, _ := createTestBackendWithGraph(t)

	tests := []struct {
		name  string
		entry *entities.PatchEntry
		want  bool
	}{
		{
			name: "temp_path_state_ignored",
			entry: &entities.PatchEntry{
				Path:  "out/custom_tmp/scratch.tmp",
				Mode:  entities.FileModeRegular,
				State: entities.PatchEntryInfoTempPath,
			},
			want: true,
		},
		{
			name: "soong_temp_without_temp_path_state_not_ignored",
			entry: &entities.PatchEntry{
				Path:  "out/soong/.temp/scratch.tmp",
				Mode:  entities.FileModeRegular,
				State: entities.PatchEntryStateExtraRead,
			},
			want: false,
		},
		{
			name: "regular_input_not_ignored",
			entry: &entities.PatchEntry{
				Path:  "src/main.cpp",
				Mode:  entities.FileModeRegular,
				State: entities.PatchEntryStateIn,
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := b.ignoreMatch(tc.entry); got != tc.want {
				t.Errorf("ignoreMatch(%+v) = %v, want %v", tc.entry, got, tc.want)
			}
		})
	}
}
