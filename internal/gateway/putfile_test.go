package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func putFile(g *gw, tok, uid, p, body, sha string) (int, []byte) {
	req, _ := http.NewRequest("PUT", g.ts.URL+base+"/"+uid+"/file?path="+p, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	if sha != "" {
		req.Header.Set("X-Content-SHA256", sha)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	var b [4096]byte
	n, _ := resp.Body.Read(b[:])
	return resp.StatusCode, b[:n]
}

func hexSHA(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func TestPutFileSingleRequest(t *testing.T) {
	g := newGW(t)
	must(t, os.MkdirAll(filepath.Join(g.vol, "d"), 0o755))
	code, b := putFile(g, "tok-alice", "uid-1", "/d/a.txt", "hello", hexSHA("hello"))
	if code != 200 {
		t.Fatalf("%d %s", code, b)
	}
	var r struct {
		SHA256 string `json:"sha256"`
	}
	must(t, json.Unmarshal(b, &r))
	if r.SHA256 != hexSHA("hello") {
		t.Fatalf("%s", b)
	}
	if got, _ := os.ReadFile(filepath.Join(g.vol, "d", "a.txt")); string(got) != "hello" {
		t.Fatalf("%q", got)
	}
	// index updated without a rescan
	pg := g.page("tok-alice", "path=/d&consistency=index-only")
	found := false
	for _, e := range pg.Entries {
		found = found || e.Name == "a.txt"
	}
	if pg.Status == "OK" && !found {
		t.Fatal("index not updated")
	}
	code, b = putFile(g, "tok-alice", "uid-1", "/d/a.txt", "again", hexSHA("again"))
	g.wantErr(409, "exists", code, b)
	code, b = putFile(g, "tok-bob", "uid-1", "/d/b.txt", "x", hexSHA("x"))
	g.wantErr(403, "forbidden", code, b)
	code, b = putFile(g, "tok-alice", "uid-1", "/d/c.txt", "x", "")
	g.wantErr(400, "bad_request", code, b)
}

// Bigger than one part must use the chunked API (resumable); the single request is only for small files.
func TestPutFileRejectsLargeBodies(t *testing.T) {
	g := newGW(t, func(c *Config) { c.ChunkSize = 8 })
	code, b := putFile(g, "tok-alice", "uid-1", "/big.bin", "0123456789", hexSHA("0123456789"))
	g.wantErr(413, "too_large", code, b)
}

func TestPutFileIdenticalReportsExisted(t *testing.T) {
	g := newGW(t)
	code, b := putFile(g, "tok-alice", "uid-1", "/same.txt", "hello", hexSHA("hello"))
	if code != 200 {
		t.Fatalf("%d %s", code, b)
	}
	code, b = putFile(g, "tok-alice", "uid-1", "/same.txt", "hello", hexSHA("hello"))
	if code != 200 || !strings.Contains(string(b), `"existed":true`) {
		t.Fatalf("identical re-upload: %d %s", code, b)
	}
	code, b = putFile(g, "tok-alice", "uid-1", "/same.txt", "HELLO", hexSHA("HELLO"))
	g.wantErr(409, "exists", code, b)
}
