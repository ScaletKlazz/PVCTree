package coordinator

import (
	"slices"
	"testing"
)

func TestPolicyPrefixIsPVCGateway(t *testing.T) {
	p := ParsePolicy(map[string]string{"pvc-gateway.io/allow-write": "false"})
	if p.Write {
		t.Fatal("pvc-gateway.io/allow-write=false must deny writes")
	}
	// the previous prefix is not read any more...
	if p := ParsePolicy(map[string]string{"pvc-aicloud.io/allow-write": "false"}); !p.Write {
		t.Fatal("pvc-aicloud.io/* must not be read")
	}
	// ...but it is reported, so a PVC that was not relabelled is visible in the log
	got := legacyLabels(map[string]string{"pvc-aicloud.io/allow-read": "false", "pvc-gateway.io/allow-write": "false", "app": "x"})
	if !slices.Equal(got, []string{"pvc-aicloud.io/allow-read"}) {
		t.Fatalf("legacy: %v", got)
	}
}
