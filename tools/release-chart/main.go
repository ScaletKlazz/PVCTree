// Command release-chart prepares an OCI chart with the published image digests.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/version"
)

var (
	repositoryName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)
	imageDigest    = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

type options struct {
	chart, output, digests, repository, version string
	check                                       bool
}

func main() {
	var o options
	flag.StringVar(&o.chart, "chart", "charts/pvctree", "source chart directory")
	flag.StringVar(&o.output, "output", "tmp/release-chart", "new directory for the release copy")
	flag.StringVar(&o.digests, "digests", "tmp/digests", "directory containing gateway.digest, agent.digest and web.digest")
	flag.StringVar(&o.repository, "repository", "", "GitHub owner/repository")
	flag.StringVar(&o.version, "version", "", "release SemVer, without the v prefix")
	flag.BoolVar(&o.check, "check", false, "validate the source version without creating output")
	flag.Parse()
	if err := prepare(o); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func readYAML(name string) (*yaml.Node, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	var n yaml.Node
	if err := yaml.Unmarshal(b, &n); err != nil {
		return nil, err
	}
	if len(n.Content) != 1 || n.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s must contain one YAML mapping", name)
	}
	return n.Content[0], nil
}

func field(n *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

func setString(n *yaml.Node, key, value string) {
	v := field(n, key)
	if v == nil {
		v = &yaml.Node{}
		n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, v)
	}
	*v = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func prepare(o options) error {
	v, err := version.ParseSemantic(o.version)
	if err != nil || v.String() != o.version || strings.Contains(o.version, "+") {
		return errors.New("version must be canonical SemVer without v or build metadata")
	}
	if !repositoryName.MatchString(o.repository) {
		return errors.New("repository must be GitHub owner/repository")
	}
	chart, err := readYAML(filepath.Join(o.chart, "Chart.yaml"))
	if err != nil {
		return err
	}
	if n := field(chart, "name"); n == nil || n.Value != "pvctree" {
		return errors.New("expected the pvctree chart")
	}
	if n := field(chart, "version"); n == nil || n.Value != o.version {
		return errors.New("release tag version must equal Chart.yaml version")
	}
	if o.check {
		return nil
	}
	values, err := readYAML(filepath.Join(o.chart, "values.yaml"))
	if err != nil {
		return err
	}
	images := field(values, "images")
	if images == nil || images.Kind != yaml.MappingNode {
		return errors.New("values.yaml is missing the images mapping")
	}
	owner := strings.ToLower(strings.Split(o.repository, "/")[0])
	for _, component := range []string{"gateway", "agent", "web"} {
		b, err := os.ReadFile(filepath.Join(o.digests, component+".digest"))
		if err != nil {
			return err
		}
		digest := strings.TrimSpace(string(b))
		if !imageDigest.MatchString(digest) {
			return fmt.Errorf("invalid published digest for %s", component)
		}
		image := field(images, component)
		if image == nil || image.Kind != yaml.MappingNode {
			return fmt.Errorf("missing image configuration for %s", component)
		}
		setString(image, "repository", "ghcr.io/"+owner+"/pvctree-"+component)
		setString(image, "tag", "v"+o.version)
		setString(image, "digest", digest)
	}
	setString(chart, "appVersion", o.version)
	annotations := field(chart, "annotations")
	if annotations == nil {
		annotations = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		chart.Content = append(chart.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "annotations"}, annotations)
	}
	if annotations.Kind != yaml.MappingNode {
		return errors.New("chart annotations must be a mapping")
	}
	setString(annotations, "org.opencontainers.image.source", "https://github.com/"+o.repository)
	setString(annotations, "org.opencontainers.image.licenses", "Apache-2.0")
	source, err := filepath.Abs(o.chart)
	if err != nil {
		return err
	}
	dest, err := filepath.Abs(o.output)
	if err != nil {
		return err
	}
	if dest == source || strings.HasPrefix(dest, source+string(os.PathSeparator)) {
		return errors.New("output must be outside the source chart")
	}
	if _, err := os.Stat(dest); !errors.Is(err, fs.ErrNotExist) {
		return errors.New("output must be a new directory")
	}
	if err := filepath.WalkDir(source, func(name string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, name)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("non-regular chart entry: %s", rel)
		}
		b, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	}); err != nil {
		return err
	}
	for name, n := range map[string]*yaml.Node{"Chart.yaml": chart, "values.yaml": values} {
		b, err := yaml.Marshal(n)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dest, name), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}
