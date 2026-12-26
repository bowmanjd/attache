//go:build linux

package agent

import (
	"fmt"
	"os"
)

func setChildOOMScoreAdj(pid int, score int) {
	path := fmt.Sprintf("/proc/%d/oom_score_adj", pid)
	_ = os.WriteFile(path, []byte(fmt.Sprintf("%d\n", score)), 0o600)
}
