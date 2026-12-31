# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Static bash completion wrapper shipped in abfs-common.
# Note: Unversioned across installed ABFS releases; this is an acceptable
# limitation because the wrapper delegates dynamically to 'abfs completion'
# and is not expected to change across versions.

_abfs_completion() {
    local cur prev words cword
    _get_comp_words_by_ref -n : cur prev words cword
    local IFS=$'\n'
    local completions
    completions="$("${words[0]}" completion "$cur" "$cword" "${words[@]:1}")"
    COMPREPLY=($(compgen -W "$completions" -- "$cur"))
}

complete -o nospace -F _abfs_completion abfs
