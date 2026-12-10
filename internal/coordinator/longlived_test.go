package coordinator

import (
	"testing"
	"time"
)

// The temporary agent lives until the PVC is deleted or a node agent takes over; idleness alone never removes it.
func TestTempAgentIsNotReclaimedWhenIdle(t *testing.T) {
	f := newFix(t, func(c *Config) { c.IdleTTL = 0 })
	f.std()
	f.startAgent()
	f.c.Release("uid-1")
	f.clk.advance(30 * 24 * time.Hour)
	f.rec("uid-1")
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("an idle temporary agent must stay")
	}
	if got := f.access("uid-1"); got != AccessAgentServing {
		t.Fatalf("access %s", got)
	}
	if _, err := f.resolve(DemandBrowse); err != nil {
		t.Fatalf("its route must stay published: %v", err)
	}
}

func TestLongLivedAgentStillLeavesOnPVCDeletion(t *testing.T) {
	f := newFix(t, func(c *Config) { c.IdleTTL = 0 })
	f.std()
	f.startAgent()
	f.markDeleting("data")
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("PVC deletion must remove the agent")
	}
}

func TestLongLivedAgentStillHandsOverToNodeAgent(t *testing.T) {
	f := newFix(t, func(c *Config) { c.IdleTTL = 0 })
	f.rwo() // RWX-style: a workload mount appears and the node agent serves
	f.startAgent()
	f.workload("node-a", nodeAddr, 1)
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("node agent takeover must remove the temporary agent")
	}
	if got := f.access("uid-1"); got != AccessNodeServing && got != AccessWaiting {
		t.Fatalf("access %s", got)
	}
}

func TestIdleTTLZeroIsTheDefault(t *testing.T) {
	c := New(Config{ClusterID: "c1", AgentImage: "a", TokenSecret: master}, nil, Hooks{})
	if c.cfg.IdleTTL != 0 {
		t.Fatalf("default IdleTTL must be 0 (no idle reclaim), got %s", c.cfg.IdleTTL)
	}
}
