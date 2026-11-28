# Benchmark: Materialize against git

What it measures: the time to put the same paths of the same commit on disk,
through `forge-agentd` (Materialize) and through git, on a real repository.
`cmd/forge-bench` runs it.

## Subject

- Repository `go-vcs/forge`, commit `4804a9911cfeadbedeaf0f6be9a1a6979016958b`
  (a real, signed squash-merge commit, the one of agentd#10).
- Paths `cmd`, `proto`, `go.mod`: every variant checks out exactly these.

## Variants

| variant | what runs |
|---|---|
| `agentd-cold` | a fresh `forge-agentd` over an empty cache, then `forge-agent materialize` |
| `agentd-warm` | the same daemon again (memory and disk cache warm) |
| `agentd-disk` | the daemon restarted over the filled disk cache (memory empty) |
| `git-full` | `git clone --no-checkout`, then `git checkout <commit> -- <paths>` |
| `git-sparse` | `git clone --filter=blob:none --sparse --no-checkout`, `sparse-checkout set --no-cone`, `git checkout <commit>` |

## Method

- One core: the daemon, the client and git run with `GOMAXPROCS=1`,
  `pack.threads=1`, `index.threads=1`, `checkout.workers=1`. macOS has no
  `taskset`, so this limits Go and git threads, not the scheduler.
- The user's git configuration is out of the way (`GIT_CONFIG_GLOBAL=/dev/null`,
  `GIT_CONFIG_NOSYSTEM=1`).
- Rounds are interleaved: each round runs the three groups (agentd, git-full,
  git-sparse), starting from a different one each time. At least 5 rounds.
- `uptime` is read before each round. A round whose 1-minute or 5-minute load is
  above 8 is dropped; after two dropped rounds in a row the run stops and says
  so. The load after each round is recorded too.
- Requests and bytes are counted by loopback reverse proxies in front of
  `api.github.com` and `github.com`. The daemon is started with
  `--api-url` and `--git-url` pointing at them, and git clones through the git
  one, so both sides are counted the same way: response body bytes as they
  crossed the wire (compression left as negotiated). Counting git by
  `GIT_TRACE_CURL` does not work: `GIT_TRACE_CURL_NO_DATA` drops every
  "Recv data" line, which is why the first harness read 0 bytes.
- The checked-out tree is walked after each sample (file count and bytes,
  `.git` left out): every variant must produce the same tree, and a row whose
  samples differ is marked INCONSISTENT.
- Median and spread (min-max) are reported, not the mean.
- Nothing else runs on the machine during a measurement.

## Run

```
forge-bench --agentd forge-agentd --agent forge-agent --token-file <file> \
  --repo go-vcs/forge --commit 4804a9911cfeadbedeaf0f6be9a1a6979016958b \
  --path cmd --path proto --path go.mod \
  --work <durable dir> --out result.json --rounds 5
```

`forge-agentd` and `forge-agent` are built from a clean clone of the release tag
under test.

## Results

Measured 2026-11-28 on a shared macOS machine (arm64), with `forge-agentd` and
`forge-agent` built from a clean clone of tag `v0.4.1` (2cf739b2) and
`forge-bench` from this branch. 5 rounds under the bound, 1 attempt dropped.
Every variant produced the same tree (23 files, 98612 bytes).

| variant | rounds | median s | min-max s | upstream requests (median) | upstream bytes (median) |
|---|---|---|---|---|---|
| agentd-cold | 5 | 3.56 | 3.33-3.83 | 36 | 72582 |
| agentd-warm | 5 | 0.01 | 0.01-0.01 | 0 | 0 |
| agentd-disk | 5 | 0.01 | 0.01-0.01 | 0 | 0 |
| git-full | 5 | 0.64 | 0.58-0.71 | 3 | 374798 |
| git-sparse | 5 | 1.01 | 0.97-1.21 | 5 | 88759 |

Load (1 min / 5 min) before each round: 7.86 / 5.89, 7.87 / 5.93, 7.17 / 5.99,
7.08 / 5.99, 6.91 / 5.97; the 1-minute load after a round reached 8.04 once
(after round 2), and the attempt that followed (8.04 / 5.99) was dropped. The
load was close to the bound all along, so read the times as
indicative; the request and byte counts are exact.

The table above is the baseline of `v0.4.1`, before the bulk path (README,
"Materialize": two protocol v2 fetches replace the per-object REST requests;
tests assert 2 upstream requests for a cold materialize of up to 256 files). It
has not been re-measured on the bulk path: at the time of the change the machine
load was 70 / 46 / 29 (1, 5, 15 min), far above the bound of 8, so the harness
would have dropped every round. Run `forge-bench` as above on the new build and
replace this table when the load allows.

Reading (of the baseline): warm and disk-warm agentd are two orders of magnitude faster than any
git variant, and agentd fetches fewer bytes than either (about 73 KB against 89
KB for the blobless sparse clone), but a cold agentd takes 3.56 s against 1.01 s
for the sparse clone, over 36 upstream requests against 5.
