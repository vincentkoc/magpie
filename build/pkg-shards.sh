#!/usr/bin/env bash
# pkg-shards.sh I N: reads import paths on stdin and prints the ones that go
# in share I (1..N) of N, so N runners can test them at once. macOS CI ran
# every package but the gateway in one step on a 3-core runner: ~2250s of
# package time took ~58 minutes of wall time, and the job reached its cap
# with no test failing (#6903).
#
# Each package goes to the share with the least time so far, the slowest
# first (longest processing time first). Median uncached macOS seconds
# in runs 50459025806, 50461596113, 50464572324 and 50466904634, for
# packages taking at least 20s. The root package links the Windows binaries
# and the Mac app (lean_test.go). Unlisted packages count as 5s.
# Stale times only make shares less even. Every share computes the same split.
set -euo pipefail
i=$1 n=$2
awk -v want="$i" -v n="$n" '
BEGIN {
	secs["github.com/yetone/magpie"] = 436
	split("library 414 agent 336 provider 271 plugin 241 claudetui 219 gui 214 usage 193 cli 165 davsync 108 sessions 104 imgmask 38 profile 27 update 27 pii 24 backup 23 memory 22 redact 20", w, " ")
	for (k = 1; k in w; k += 2) secs["github.com/yetone/magpie/internal/" w[k]] = w[k + 1]
	# Only 1/3 runs go vet before the tests (.github/workflows/test.yml).
	if (n == 3) load[1] = 207
}
NF { p[++m] = $1; t[m] = ($1 in secs) ? secs[$1] : 5 }
END {
	if (want < 1 || want > n) { print "share " want " of " n "?" > "/dev/stderr"; exit 2 }
	# slowest first; ties by name, so every share sorts the same way
	for (a = 2; a <= m; a++) for (b = a; b > 1 && (t[b] > t[b-1] || (t[b] == t[b-1] && p[b] < p[b-1])); b--) {
		x = p[b]; p[b] = p[b-1]; p[b-1] = x; x = t[b]; t[b] = t[b-1]; t[b-1] = x
	}
	for (k = 1; k <= m; k++) {
		best = 1
		for (s = 2; s <= n; s++) if (load[s] < load[best]) best = s
		load[best] += t[k]
		if (best == want) print p[k]
	}
}'
