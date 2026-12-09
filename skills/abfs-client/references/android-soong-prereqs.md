# Android / Soong Prerequisites for ABFS

## Which Trees Need Patches

- **Android 17 and later:** `platform/build/soong` supports ABFS natively. Run `abfs setup "$PWD"` and build.
- **Older branches (Android 14, 15, and 16, including OEM and AAOS forks):** `platform/build/soong` needs an ABFS reference patch before an ABFS build works. Android 16 branches do not have a dedicated AOSP tag in the table below; check whether `aosp_EOL` is an ancestor or backport the closest reference patch.
- **Patches:** https://android-review.googlesource.com/q/hashtag:abfs_reference_patches

## Reference Patches

There is one reference patch per baseline. Each is a single commit that holds all ABFS changes for that baseline, and its parent is the baseline commit:

| Baseline | Baseline commit in `platform/build/soong` | Reference patch |
| :--- | :--- | :--- |
| `aosp_EOL` | `d046c2afef08` | https://android-review.googlesource.com/c/platform/build/soong/+/3821923 |
| `android-15.0.0_r36` | `333d2b3687b3` | https://android-review.googlesource.com/c/platform/build/soong/+/3821943 |
| `android-15.0.0_r1` | `3fe78dc9b32f` | https://android-review.googlesource.com/c/platform/build/soong/+/3821924 |
| `android-14.0.0_r27` | `84317c337e25` | https://android-review.googlesource.com/c/platform/build/soong/+/3821945 |

- `aosp_EOL` is the last commit on the public AOSP `main` branch. It is not a tag. The other three are AOSP release tags.
- The patches show as **Abandoned** in Gerrit. They are reference patches and were never merged, so they are not in any AOSP branch.

## Find Out Where a Branch Stands

Mount the branch, then run the check (`MOUNT` is the mount point, as set in SKILL.md Step 4):

```bash
bash scripts/check_soong_prereqs.sh --mount-root "${MOUNT:?}"
```

The script runs `git merge-base --is-ancestor <baseline> HEAD` in `<mount-root>/build/soong` for each baseline in the table, newest first, and also checks whether `SOONG_NINJA` hooks are already present in `build/soong`. It prints the newest baseline that is an ancestor of `HEAD` and the reference patch for it. It finds a baseline by its tag, or by its commit when the tag is missing.

If no baseline matches, the branch is not built on any of them (for example a tag on a different Android 14/16 release branch). Expect to backport a patch by hand. Pass `--verbose` to also print missing local baselines and the `git fetch` command when a baseline already matched.

## Apply the Patch

1. Open the reference patch the script printed.
2. Cherry-pick it into `build/soong` on your branch. Gerrit's **Download** menu on the change gives the `git fetch ... && git cherry-pick FETCH_HEAD` command.
3. Run setup and build:
   ```bash
   cd "${MOUNT:?}"
   abfs setup "$PWD"
   source build/envsetup.sh
   lunch <target>
   m droid
   ```
4. Check the result. The build banner must show `SOONG_NINJA=ninjago`, and the build must log `Saved BuildInfo for <id> with hash <hash>`. Inspect that hash with `abfs inspect <hash>`.
