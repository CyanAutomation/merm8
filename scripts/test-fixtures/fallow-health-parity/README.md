# Fallow health parity fixtures

These are raw JSON health reports captured from both installed CLIs against the same clean `origin/main` source commit, `6e9eea0319fab28d75b1e2bda033657f3af61195`. The covered reports used the same V8 coverage capture; the other pair used Fallow's static coverage estimate.

The snapshots are intentionally retained verbatim so the regression test checks tool output rather than hand-authored summaries. On the covered input, Fallow 3.59.1 reports zero functions over threshold while 4.0.1 reports four. On the static estimate, v3 reports 13 and fails its health gate, while v4 reports 20 and passes its default health gate. Both covered reports match 827 of 884 coverage entries across 53 files.

The v3 health gate therefore remains mandatory in `fallow-v3-compat` until equivalent behavior is established. The v4 audit is also run with the current configured error severities, plus a no-coverage audit matching hosted execution.
