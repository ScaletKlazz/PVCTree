// Package gateway is the HTTP API of docs/api.md: users and grants, file browsing through the indexer,
// write operations, chunked uploads and downloads that are proxied to the Agent chosen by the coordinator.
package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"sync"

	"pvc-gateway/internal/auth"
)

type Grant struct {
	Namespace string `json:"namespace"` // path.Match pattern: an exact name, "*" (any), "team-*", "d?ta", "[ab]-x"
	PVC       string `json:"pvc"`       // same syntax, matched against the PVC name
	Perm      string `json:"perm"`      // read | write (write includes read)
}

type User struct {
	Name   string  `json:"name"`
	Token  string  `json:"token"`
	Grants []Grant `json:"grants"`
}

// Users is the static user table (demo: PVCGW_USERS_FILE; replaced by the platform JWT on integration).
type Users struct {
	mu    sync.RWMutex
	users []User
	sums  [][sha256.Size]byte
}

// Authed is an authenticated user.
type Authed struct {
	Name   string
	grants []Grant
}

func ParseUsers(b []byte) (*Users, error) {
	var f struct {
		Users []User `json:"users"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("users: %w", err)
	}
	u := &Users{}
	for _, x := range f.Users {
		if err := u.add(x); err != nil {
			return nil, err
		}
	}
	return u, nil
}

func (u *Users) add(x User) error {
	if x.Name == "" || x.Token == "" {
		return fmt.Errorf("users: name and token are required")
	}
	for _, g := range x.Grants {
		if g.Namespace == "" || g.PVC == "" || (g.Perm != auth.PermRead && g.Perm != auth.PermWrite) {
			return fmt.Errorf("users: %s: grants need namespace, pvc and perm read|write", x.Name)
		}
		for _, p := range []string{g.Namespace, g.PVC} {
			if !validPattern(p) {
				return fmt.Errorf("users: %s: bad grant pattern %q: %w", x.Name, p, path.ErrBadPattern)
			}
		}
	}
	sum := sha256.Sum256([]byte(x.Token))
	u.mu.Lock()
	defer u.mu.Unlock()
	for i, o := range u.users {
		if o.Name == x.Name || subtle.ConstantTimeCompare(u.sums[i][:], sum[:]) == 1 {
			return fmt.Errorf("users: duplicate name or token for %s", x.Name)
		}
	}
	u.users = append(u.users, x)
	u.sums = append(u.sums, sum)
	return nil
}

// Authenticate compares digests in constant time and visits every user, so timing does not reveal which token prefix matched.
func (u *Users) Authenticate(token string) *Authed {
	if u == nil || token == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(token))
	u.mu.RLock()
	defer u.mu.RUnlock()
	hit := -1
	for i := range u.sums {
		if subtle.ConstantTimeCompare(u.sums[i][:], sum[:]) == 1 {
			hit = i
		}
	}
	if hit < 0 {
		return nil
	}
	return &Authed{Name: u.users[hit].Name, grants: u.users[hit].Grants}
}

func (u *Users) ByName(name string) *Authed {
	if u == nil {
		return nil
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	for _, x := range u.users {
		if x.Name == name {
			return &Authed{Name: x.Name, grants: x.Grants}
		}
	}
	return nil
}

// validPattern reports whether p is a well-formed path.Match pattern. path.Match stops parsing at the first mismatch, so a
// malformed tail goes unnoticed against a single probe string; matching against a name made of every byte that can appear in
// the pattern forces the whole pattern to be parsed.
func validPattern(p string) bool {
	for _, probe := range []string{"", "a", p, strings.Repeat("a", len(p)+1)} {
		if _, err := path.Match(p, probe); err != nil {
			return false
		}
	}
	return true
}

// match is path.Match, but a name that is empty or contains "/" never matches (Kubernetes names have neither, and "*" in
// path.Match would otherwise stop at a "/" in an unexpected way).
func match(pattern, name string) bool {
	if name == "" || strings.Contains(name, "/") {
		return false
	}
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

// Allows reports whether some grant covers (namespace, pvc) with at least perm. Namespace and pvc in a grant are path.Match
// patterns, so "pvcgw-*" matches every PVC whose name starts with "pvcgw-".
func (a *Authed) Allows(namespace, pvc, perm string) bool {
	for _, g := range a.grants {
		if match(g.Namespace, namespace) && match(g.PVC, pvc) && auth.Allows(g.Perm, perm) {
			return true
		}
	}
	return false
}

// perm is the strongest permission the user has on the PVC ("" when none); cursors are bound to it.
func (a *Authed) perm(namespace, pvc string) string {
	for _, p := range []string{auth.PermWrite, auth.PermRead} {
		if a.Allows(namespace, pvc, p) {
			return p
		}
	}
	return ""
}
