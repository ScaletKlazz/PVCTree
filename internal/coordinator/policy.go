package coordinator

import (
	"slices"
	"strings"
)

// Policy is what the PVC's labels allow pvc-gateway to do. Labels only narrow what a user may do, never widen it.
// See docs/pvc-policy-labels.md.
type Policy struct {
	Mount   bool     `json:"mount"`
	Read    bool     `json:"read"`
	Write   bool     `json:"write"`
	Invalid []string `json:"invalid"` // label keys whose value is not "true" or "false"
}

const (
	LabelAllowMount = "pvc-gateway.io/allow-mount"
	LabelAllowRead  = "pvc-gateway.io/allow-read"
	LabelAllowWrite = "pvc-gateway.io/allow-write"

	// legacyPrefix is the previous policy label prefix. It is not read; PVCs still carrying it are logged.
	legacyPrefix = "pvc-aicloud.io/allow-"
)

// DefaultPolicy allows everything: a PVC without labels behaves as before. Invalid is an empty slice, never nil, because it is
// serialised as [] for the frontend.
func DefaultPolicy() Policy { return Policy{Mount: true, Read: true, Write: true, Invalid: []string{}} }

// ParsePolicy reads the allow-* labels. Only the exact strings "true" and "false" are accepted. Any other value (including an
// empty one, "False", "no", "1") counts as false and its key is listed in Invalid, so a typo fails closed and is visible.
// read=false makes write=false: unreadable also means unwritable.
func ParsePolicy(labels map[string]string) Policy {
	p := DefaultPolicy()
	p.Invalid = []string{}
	for _, k := range []string{LabelAllowMount, LabelAllowRead, LabelAllowWrite} {
		v, set := labels[k]
		if !set {
			continue
		}
		var ok bool
		var val bool
		switch v {
		case "true":
			ok, val = true, true
		case "false":
			ok, val = true, false
		}
		if !ok {
			p.Invalid = append(p.Invalid, k) // keys are visited in a fixed order: the list is deterministic
		}
		switch k {
		case LabelAllowMount:
			p.Mount = val
		case LabelAllowRead:
			p.Read = val
		case LabelAllowWrite:
			p.Write = val
		}
	}
	if !p.Read {
		p.Write = false
	}
	return p
}

// samePolicy compares for change detection (label updates arrive as whole objects).
func samePolicy(a, b Policy) bool {
	return a.Mount == b.Mount && a.Read == b.Read && a.Write == b.Write && slices.Equal(a.Invalid, b.Invalid)
}

// legacyLabels lists the pre-rename policy labels still present on a PVC. They are not read any more; the coordinator logs them
// once per PVC so a stale label is visible instead of silently doing nothing.
func legacyLabels(labels map[string]string) (out []string) {
	for k := range labels {
		if strings.HasPrefix(k, legacyPrefix) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}
