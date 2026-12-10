package gateway

import (
	"strings"
	"testing"

	"pvc-gateway/internal/auth"
)

func grantUser(t *testing.T, ns, pvc string) *Authed {
	t.Helper()
	u, err := ParseUsers([]byte(`{"users":[{"name":"u","token":"t","grants":[{"namespace":"` + ns + `","pvc":"` + pvc + `","perm":"write"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	return u.Authenticate("t")
}

func TestGrantPatterns(t *testing.T) {
	for name, tc := range map[string]struct {
		ns, pvc   string
		reqNS     string
		reqPVC    string
		wantAllow bool
	}{
		"exact":                 {"example-research", "data", "example-research", "data", true},
		"exact, other pvc":      {"example-research", "data", "example-research", "data2", false},
		"exact, other ns":       {"example-research", "data", "example-research2", "data", false},
		"star star":             {"*", "*", "any", "thing", true},
		"prefix pvc":            {"example-research", "pvcgw-*", "example-research", "pvcgw-example-rwo", true},
		"prefix pvc, bare":      {"example-research", "pvcgw-*", "example-research", "pvcgw-", true},
		"prefix pvc, no match":  {"example-research", "pvcgw-*", "example-research", "other-pvcgw-x", false},
		"prefix ns":             {"team-*", "*", "team-vision", "data", true},
		"prefix ns, no match":   {"team-*", "*", "teams", "data", false},
		"prefix both":           {"team-*", "ckpt-*", "team-llm", "ckpt-1", true},
		"suffix":                {"example-research", "*-data", "example-research", "x-data", true},
		"single char":           {"example-research", "d?ta", "example-research", "data", true},
		"star does not cross /": {"*", "a*", "ns", "a/b", false}, // names never contain '/', and path.Match must not be fooled by one
		"empty request name":    {"*", "*", "", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			a := grantUser(t, tc.ns, tc.pvc)
			if got := a.Allows(tc.reqNS, tc.reqPVC, auth.PermRead); got != tc.wantAllow {
				t.Fatalf("Allows(%q,%q) with grant {%s,%s} = %v, want %v", tc.reqNS, tc.reqPVC, tc.ns, tc.pvc, got, tc.wantAllow)
			}
		})
	}
}

func TestBadGrantPatternRejectedAtLoad(t *testing.T) {
	for _, bad := range []struct{ ns, pvc string }{
		{"example-research", "pvcgw-["}, {"[", "*"}, {"example-research", "a\\"}, {"example-research", "[a-"}, {"a[]b", "*"},
	} {
		_, err := ParseUsers([]byte(`{"users":[{"name":"u","token":"t","grants":[{"namespace":"` + bad.ns + `","pvc":"` + strings.ReplaceAll(bad.pvc, "\\", "\\\\") + `","perm":"read"}]}]}`))
		if err == nil {
			t.Errorf("pattern {%q,%q} must be rejected when the file is loaded, not silently never match", bad.ns, bad.pvc)
		} else if !strings.Contains(err.Error(), "pattern") {
			t.Errorf("the error should name the pattern problem: %v", err)
		}
	}
}

func TestGrantPatternPermissionsStillApply(t *testing.T) {
	u, err := ParseUsers([]byte(`{"users":[{"name":"u","token":"t","grants":[
		{"namespace":"example-research","pvc":"pvcgw-*","perm":"read"},{"namespace":"example-research","pvc":"pvcgw-rw-*","perm":"write"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	a := u.Authenticate("t")
	if !a.Allows("example-research", "pvcgw-x", auth.PermRead) || a.Allows("example-research", "pvcgw-x", auth.PermWrite) {
		t.Fatal("read grant by pattern")
	}
	if !a.Allows("example-research", "pvcgw-rw-1", auth.PermWrite) || a.perm("example-research", "pvcgw-rw-1") != auth.PermWrite || a.perm("example-research", "pvcgw-x") != auth.PermRead {
		t.Fatal("the strongest matching grant decides")
	}
}

func TestPatternGrantListsAndGuardsPVCsOverHTTP(t *testing.T) { // the cluster case that went wrong
	g := newGW(t)
	g.r.setPVC(pvcInfo("uid-p", "example-research", "pvcgw-example-rwo"))
	g.r.setPVC(pvcInfo("uid-q", "example-research", "unrelated-data"))
	users, err := ParseUsers([]byte(`{"users":[{"name":"pat","token":"tok-pat","grants":[{"namespace":"example-research","pvc":"pvcgw-*","perm":"write"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	g.srv.SetUsers(users)
	c, b := g.get("tok-pat", "/pvcs")
	if c != 200 || !strings.Contains(string(b), "uid-p") || strings.Contains(string(b), "uid-q") {
		t.Fatalf("%d %s", c, b)
	}
	if c, _ := g.get("tok-pat", "/uid-q/stat?path=/"); c != 403 {
		t.Fatalf("a PVC outside the pattern: %d", c)
	}
}
