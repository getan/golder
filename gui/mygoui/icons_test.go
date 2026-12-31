package mygoui

import (
	"strings"
	"testing"
)

func TestApprovalHandIsOutlinedMonochromeSVG(t *testing.T) {
	if !strings.Contains(approvalHandSVG, `fill="none"`) || !strings.Contains(approvalHandSVG, `stroke="currentColor"`) {
		t.Fatalf("approval hand is not an outlined theme-colored SVG: %s", approvalHandSVG)
	}
	if strings.Contains(approvalHandSVG, `fill="currentColor"`) {
		t.Fatalf("approval hand became a solid silhouette: %s", approvalHandSVG)
	}
}

func TestSwarmBeeIsOutlinedMonochromeSVG(t *testing.T) {
	if !strings.Contains(swarmBeeSVG, `fill="none"`) || !strings.Contains(swarmBeeSVG, `stroke="currentColor"`) {
		t.Fatalf("swarm bee is not an outlined theme-colored SVG: %s", swarmBeeSVG)
	}
	if swarmBeeIcon == nil {
		t.Fatal("swarm bee SVG was not parsed")
	}
}
