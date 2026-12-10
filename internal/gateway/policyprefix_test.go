package gateway

import (
	"testing"

	"pvc-gateway/internal/coordinator"
)

func TestPolicyLabelPrefix(t *testing.T) {
	if coordinator.LabelAllowRead != "pvc-gateway.io/allow-read" || coordinator.LabelAllowMount != "pvc-gateway.io/allow-mount" ||
		coordinator.LabelAllowWrite != "pvc-gateway.io/allow-write" {
		t.Fatalf("labels moved to pvc-gateway.io: %q %q %q", coordinator.LabelAllowMount, coordinator.LabelAllowRead, coordinator.LabelAllowWrite)
	}
	// the old prefix is not read any more, and the keys are the new ones
	p := coordinator.ParsePolicy(map[string]string{"pvc-aicloud.io/allow-read": "false"})
	if !p.Read || len(p.Invalid) != 0 {
		t.Fatalf("the old prefix must be ignored: %+v", p)
	}
	if p := coordinator.ParsePolicy(map[string]string{coordinator.LabelAllowRead: "no"}); len(p.Invalid) != 1 || p.Invalid[0] != "pvc-gateway.io/allow-read" {
		t.Fatalf("%+v", p.Invalid)
	}
}
