// SPDX-FileCopyrightText: 2026 Philipp Schröer
//
// SPDX-License-Identifier: MIT

package platform

import (
	"strings"
	"testing"

	"agw/internal/toolset"
)

// R4 (30.11.2026): the help of the computing tools names no fixed number of compute calls. It said "default 3" while
// the instance allows AGW_COMPUTE_MAX_PER_CHAT (30 in the experiments); capabilities reports what is left.
func TestComputeHelpPointsToCapabilities(t *testing.T) {
	for _, name := range []string{"create-training", "start-training"} {
		tool, ok := Lookup(name)
		if !ok {
			t.Fatalf("no tool %s", name)
		}
		if strings.Contains(tool.Desc, "default 3") {
			t.Errorf("%s still names a fixed number: %s", name, tool.Desc)
		}
		r := tool.RenderedFor(toolset.CLI, toolset.Of(toolset.CLI))
		if !strings.Contains(r.Desc, "agw-platform capabilities") || !strings.Contains(r.Desc, "names how many are left") {
			t.Errorf("%s does not point to capabilities: %s", name, r.Desc)
		}
	}
}
