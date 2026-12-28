# policy-bundle

`cmd/policy-bundle` packs a policy repo's policies into the archive that `gooci upload-single` uploads and the agent loads. `release-policies.yml`, `preview.yml` (kind `policies`) and `ci-policies.yml` all run it, so CI packs what a release packs.

```console
$ policy-bundle --dir policies --output bundle.tar.gz
"policies/data.json"
"policies/open_ssh.rego"
"policies/open_ssh_test.rego"
Packed policies: 1 policies, 1 tests, 1 data files.
```

`--dir` defaults to `policies`, and `--opa` to the `opa` on the `PATH`.

## What is in the bundle

One folder, `policies/`, whatever the directory is called in the repo: the agent opens exactly that folder in the image it downloads.

| In the policy directory | In the bundle |
| --- | --- |
| `*.rego`, tests included | At the same path under `policies/`, byte for byte. The agent doesn't evaluate `_test.rego` files. |
| `data.json`, `data.yaml`, `data.yml`, at the top or in subfolders | The same. OPA puts a file in `a/b/` at `data.a.b`. |
| No data file | Nothing: a repo without one is a normal case, and gets none. |
| Any other file, OPA's `.manifest` too | Left out, and listed in the log. A `.manifest` that names `roots` would make the agent fail to add an operator's `policy_data`. |
| A link to a policy, a data file or a directory | The run fails: OPA skips links, so the file would be missing without a word. |

A data file outside the policy directory, such as one at the root of the repo, isn't in the bundle.

The same files give the same bytes, whatever the OPA version: entries are sorted and have no times or owners.

## What is checked

The run fails, and leaves no archive to upload, when:

- the directory has no policies (tests alone don't count), since an agent has nothing to evaluate in such an image;
- a policy or data file of the directory is missing from the archive's `policies/`, or differs, or the archive has any other file;
- `opa build --bundle policies` fails on the packed folder, for example because a policy doesn't compile, a data file isn't an object, or two data files set the same key;
- `opa check --bundle policies` fails on it: a data file sets a value that a policy defines, which `opa build` lets through and the agent stops at.

`ci-policies.yml` passes `--allow-no-policies`: a policy directory with no policies yet, as in a new repo, is a notice there (`no policies yet, nothing to pack`). Everything else in the list still fails, with or without policies. Releases and previews don't pass it.

## Why not the output of `opa build`

`opa build` only checks the bundle, with `opa check`; what it writes is thrown away. Up to OPA 1.22.0 it kept the path it was called with (`policies/…`), and 1.23.0 writes the policies at the root of the archive, where the agent doesn't find them. Every version merges the data files into one `data.json` at the root, outside the folder the agent loads.

## Data files and `policy_data`

The agent loads the data files with the policies, then writes the plugin's `policy_data` over them. An operator's value wins, but an object is merged with the shipped one, key by key: if the file has `{"approval": true}` and the operator sets `{"Env": "prod"}` for the same key, both apply. An operator can change a shipped key inside an object, but can't drop it. A list is replaced as a whole.

Images released before this tool had no data files in `policies/`, so a repo's first release with it can change results in every direction: a check that passed can fail, one that failed can pass, and one that gave a result can be skipped, or the reverse.

Plugins built with an agent library before v0.7.0 never read `policy_data`: they use the data files, and `policy_data` can't change those values.
