package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func fixture(t *testing.T) options {
	t.Helper()
	o := options{
		chart: t.TempDir(), output: filepath.Join(t.TempDir(), "chart"),
		digests: t.TempDir(), repository: "ScaletKlazz/PVCTree", version: "0.1.0",
	}
	if err := os.CopyFS(o.chart, os.DirFS("../../charts/pvctree")); err != nil {
		t.Fatal(err)
	}
	chart, err := readYAML(filepath.Join(o.chart, "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	setString(chart, "version", o.version)
	b, err := yaml.Marshal(chart)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(o.chart, "Chart.yaml"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	// All three digests are syntactically valid, distinct SHA-256 placeholders.
	for i, c := range []string{"gateway", "agent", "web"} {
		if err := os.WriteFile(filepath.Join(o.digests, c+".digest"), []byte("sha256:"+strings.Repeat(string(rune('a'+i)), 64)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return o
}

func TestPreparePinsPublishedImagesWithoutChangingSource(t *testing.T) {
	o := fixture(t)
	before, err := os.ReadFile(filepath.Join(o.chart, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := prepare(o); err != nil {
		t.Fatal(err)
	}
	v, err := readYAML(filepath.Join(o.output, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range []string{"gateway", "agent", "web"} {
		img := field(field(v, "images"), c)
		if field(img, "repository").Value != "ghcr.io/scaletklazz/pvctree-"+c || field(img, "tag").Value != "v0.1.0" ||
			field(img, "digest").Value != "sha256:"+strings.Repeat(string(rune('a'+i)), 64) {
			t.Fatalf("incorrect release image %s", c)
		}
	}
	if field(v, "existingSecret").Value != "pvc-gateway" {
		t.Fatal("authentication Secret reference changed")
	}
	chart, err := readYAML(filepath.Join(o.output, "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if field(chart, "appVersion").Value != "0.1.0" || field(field(chart, "annotations"), "org.opencontainers.image.source").Value != "https://github.com/ScaletKlazz/PVCTree" {
		t.Fatal("release metadata missing")
	}
	after, err := os.ReadFile(filepath.Join(o.chart, "values.yaml"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("source values were changed")
	}
	if _, err := os.Stat(filepath.Join(o.output, "templates", "gateway.yaml")); err != nil {
		t.Fatal("chart templates were not copied")
	}
}

func TestCheckDoesNotRequireDigestsOrWriteFiles(t *testing.T) {
	o := fixture(t)
	o.check, o.digests = true, "missing-digest-directory"
	if err := prepare(o); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(o.output); !os.IsNotExist(err) {
		t.Fatal("version check wrote output")
	}
}

func TestRejectInvalidOrMismatchedReleaseVersion(t *testing.T) {
	for _, bad := range []string{"", "v0.1.0", "0.1", "0.1.0+build", "0.2.0", "0.1.0\nowner=other"} {
		t.Run(bad, func(t *testing.T) {
			o := fixture(t)
			o.version = bad
			if err := prepare(o); err == nil {
				t.Fatal("invalid or mismatched version accepted")
			}
			if _, err := os.Stat(o.output); !os.IsNotExist(err) {
				t.Fatal("invalid release created output")
			}
		})
	}
}

func TestRequireAllImageDigests(t *testing.T) {
	for _, c := range []string{"gateway", "agent", "web"} {
		t.Run(c, func(t *testing.T) {
			o := fixture(t)
			if err := os.Remove(filepath.Join(o.digests, c+".digest")); err != nil {
				t.Fatal(err)
			}
			if err := prepare(o); err == nil {
				t.Fatal("missing published image accepted")
			}
			if _, err := os.Stat(o.output); !os.IsNotExist(err) {
				t.Fatal("incomplete release created output")
			}
		})
	}
}

func TestProtectExistingAndSourceDirectories(t *testing.T) {
	for _, which := range []string{"existing", "source", "nested"} {
		t.Run(which, func(t *testing.T) {
			o := fixture(t)
			switch which {
			case "existing":
				o.output = t.TempDir()
			case "source":
				o.output = o.chart
			case "nested":
				o.output = filepath.Join(o.chart, "generated")
			}
			if err := prepare(o); err == nil {
				t.Fatal("unsafe output directory accepted")
			}
		})
	}
}
