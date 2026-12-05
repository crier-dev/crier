# RELEASE-034 — v0.7.0 release notes reconciliation

Release remains NO CUT; the exact-head bunker-e2e blocker is INT-CI-052.

Candidate census SHA (HEAD before this documentation-only repair commit):
`d71b7ab9fd3a2338fd27e8bfade5be1acaa9db40`. The repair commit itself is a
`docs` commit, so it does not add a feat, fix, or perf entry. Its SHA cannot be
embedded in its own tree without changing that SHA. Re-run the check at the
final commit if additional commits are introduced.

Census source command:

```sh
git log v0.6.1..d71b7ab9fd3a2338fd27e8bfade5be1acaa9db40 --no-merges --pretty='%h%x09%s'
```

Result: 561 non-merge commits, including 52 product-typed commits: 7 feat,
40 fix, 5 perf. The preamble changed from 7 feat / 39 fix / 5 perf to
7 feat / 40 fix / 5 perf.

For the before and after checks, the following read-only checker derived the
census from HEAD, filtered conventional feat/fix/perf subjects, and required
each exact abbreviated SHA to occur in the [0.7.0] section:

```sh
python3 -c 'import subprocess,re,collections,pathlib; c=subprocess.check_output(["git","rev-parse","HEAD"],text=True).strip(); log=subprocess.check_output(["git","log","v0.6.1.."+c,"--no-merges","--pretty=%h%x09%s"],text=True); entries=[line.split("\t",1) for line in log.splitlines()]; product=[(s,t) for s,t in entries if re.match(r"^(feat|fix|perf)(?:\([^)]*\))?!?:",t)]; text=pathlib.Path("CHANGELOG.md").read_text().split("## [0.7.0]",1)[1].split("\n## [",1)[0]; missing=[(s,t) for s,t in product if not re.search(r"(?<![0-9a-f])"+re.escape(s)+r"(?![0-9a-f])",text)]; counts=collections.Counter(re.match(r"^(feat|fix|perf)",t).group(1) for s,t in product); bodies=subprocess.check_output(["git","log","v0.6.1.."+c,"--no-merges","--format=%B%x00"],text=True); print("candidate:",c); print("counts:",dict(counts),"product:",len(product),"nonmerge:",len(entries)); print("missing:",missing); print("BREAKING CHANGE footers:",len(re.findall(r"(?m)^BREAKING CHANGE:",bodies))); print("type! subjects:",[(s,t) for s,t in entries if re.match(r"^[a-z]+(?:\([^)]*\))?!:",t)])'
```

Before: `missing: [('ef850aa3', 'fix(agent-ecosystem): replace undeclared requests dep with stdlib urllib in echo_sink')]`

After: `missing: []`

Breaking-change check: `BREAKING CHANGE footers: 0`; `type! subjects: []`.

Release gate output from the repaired working tree at the candidate HEAD:

```text
$ bash scripts/check-release-pin.sh v0.7.0
PASS  check-release-pin: /home/kara/worktrees/crier-RELEASE-034/README.md matches v0.7.0 (3 pinned occurrence(s) across the 3 pin sites)
$ bash scripts/check-openapi-version.sh v0.7.0
PASS  check-openapi-version: info.version 0.7.0 matches v0.7.0; copies identical
```
