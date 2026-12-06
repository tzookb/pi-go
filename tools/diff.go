package tools

import (
	"fmt"
	"strings"
)

// UnifiedDiff returns a unified line diff with the given context and the 1-based line of the
// first change in the new text. Common prefix/suffix are trimmed before an LCS on the middle;
// very large middles fall back to a plain replace hunk.
func UnifiedDiff(oldText, newText string, context int) (string, int) {
	a := strings.Split(oldText, "\n")
	b := strings.Split(newText, "\n")
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	if pre == len(a) && pre == len(b) {
		return "", 0
	}
	midA, midB := a[pre:len(a)-suf], b[pre:len(b)-suf]

	type op struct {
		kind byte // ' ', '-', '+'
		text string
	}
	var ops []op
	for i := 0; i < pre; i++ {
		ops = append(ops, op{' ', a[i]})
	}
	if len(midA)*len(midB) > 4_000_000 {
		for _, l := range midA {
			ops = append(ops, op{'-', l})
		}
		for _, l := range midB {
			ops = append(ops, op{'+', l})
		}
	} else {
		n, m := len(midA), len(midB)
		dp := make([][]int32, n+1)
		for i := range dp {
			dp[i] = make([]int32, m+1)
		}
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if midA[i] == midB[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else {
					dp[i][j] = max(dp[i+1][j], dp[i][j+1])
				}
			}
		}
		i, j := 0, 0
		for i < n || j < m {
			switch {
			case i < n && j < m && midA[i] == midB[j]:
				ops = append(ops, op{' ', midA[i]})
				i++
				j++
			case j < m && (i == n || dp[i][j+1] >= dp[i+1][j]):
				ops = append(ops, op{'+', midB[j]})
				j++
			default:
				ops = append(ops, op{'-', midA[i]})
				i++
			}
		}
	}
	for i := len(a) - suf; i < len(a); i++ {
		ops = append(ops, op{' ', a[i]})
	}

	// Group ops into hunks with context.
	var out strings.Builder
	first := pre + 1
	idx := 0
	oldLine, newLine := 1, 1
	for idx < len(ops) {
		// find next change
		k := idx
		for k < len(ops) && ops[k].kind == ' ' {
			k++
		}
		if k == len(ops) {
			break
		}
		start := max(idx, k-context)
		// advance line counters to start
		for p := idx; p < start; p++ {
			oldLine++
			newLine++
		}
		// extend end until a run of >2*context unchanged lines
		end := k
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}
			if run == len(ops) || run-end > 2*context {
				end = min(end+context, len(ops))
				break
			}
			end = run
		}
		oc, nc := 0, 0
		for p := start; p < end; p++ {
			if ops[p].kind != '+' {
				oc++
			}
			if ops[p].kind != '-' {
				nc++
			}
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", oldLine, oc, newLine, nc)
		for p := start; p < end; p++ {
			out.WriteByte(ops[p].kind)
			out.WriteString(ops[p].text)
			out.WriteByte('\n')
		}
		oldLine += oc
		newLine += nc
		idx = end
	}
	return out.String(), first
}
