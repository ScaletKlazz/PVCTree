package charttest

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

type object map[string]any

func helm(t *testing.T, args ...string) ([]byte, error) {
	t.Helper()
	bin := os.Getenv("HELM_BIN")
	if bin == "" {
		var err error
		bin, err = exec.LookPath("helm")
		if err != nil {
			t.Skip("Helm is required; the Helm CI job installs it")
		}
	}
	return exec.Command(bin, args...).CombinedOutput()
}

func render(t *testing.T, args ...string) []object {
	t.Helper()
	out, err := helm(t, append([]string{"template", "storage", "../pvctree", "--namespace", "storage-system"}, args...)...)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	var docs []object
	for {
		var doc object
		if err := dec.Decode(&doc); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if doc["kind"] != nil {
			docs = append(docs, doc)
		}
	}
	return docs
}

func find(t *testing.T, docs []object, kind, suffix string, dst any) {
	t.Helper()
	for _, doc := range docs {
		if doc["kind"] == kind && strings.HasSuffix(doc["metadata"].(map[string]any)["name"].(string), suffix) {
			b, err := json.Marshal(doc)
			if err == nil {
				err = json.Unmarshal(b, dst)
			}
			if err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("missing %s with name suffix %s", kind, suffix)
}

func env(t *testing.T, c corev1.Container, name string) corev1.EnvVar {
	t.Helper()
	for _, e := range c.Env {
		if e.Name == name {
			return e
		}
	}
	t.Fatalf("missing env %s", name)
	return corev1.EnvVar{}
}

func TestChartPresets(t *testing.T) {
	for _, preset := range []string{"", "kind", "registry", "ingress"} {
		t.Run("preset-"+preset, func(t *testing.T) {
			args := []string{}
			if preset != "" {
				args = append(args, "-f", filepath.Join("..", "..", "examples", "helm", preset+".values.yaml"))
			}
			docs := render(t, args...)
			for _, doc := range docs {
				if doc["kind"] == "Secret" || doc["kind"] == "Namespace" || doc["kind"] == "PersistentVolumeClaim" {
					t.Fatalf("chart must not own credentials, namespaces or user data: %s", doc["kind"])
				}
			}
			var gw appsv1.Deployment
			find(t, docs, "Deployment", "-gateway", &gw)
			if *gw.Spec.Replicas != 1 || gw.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
				t.Fatal("gateway must be single-active with Recreate")
			}
			var svc corev1.Service
			find(t, docs, "Service", "-gateway", &svc)
			if !reflect.DeepEqual(svc.Spec.Selector, gw.Spec.Template.Labels) {
				t.Fatal("gateway service does not select the gateway")
			}
			var cm corev1.ConfigMap
			find(t, docs, "ConfigMap", "-web", &cm)
			if !strings.Contains(cm.Data["default.conf"], "proxy_pass http://"+svc.Name+":8080;") ||
				!strings.Contains(cm.Data["default.conf"], "proxy_request_buffering off;") {
				t.Fatal("web upstream must match the rendered gateway and stream uploads")
			}
			var ds appsv1.DaemonSet
			find(t, docs, "DaemonSet", "-node-agent", &ds)
			if *ds.Spec.Template.Spec.AutomountServiceAccountToken || ds.Spec.Template.Spec.Volumes[0].HostPath.Path != "/var/lib/kubelet/pods" ||
				*ds.Spec.Template.Spec.Containers[0].VolumeMounts[0].MountPropagation != corev1.MountPropagationHostToContainer {
				t.Fatal("node agent must use host-to-container propagation without an API token")
			}
			if preset == "registry" {
				var role rbacv1.Role
				find(t, docs, "Role", "-pull-secrets", &role)
				if !reflect.DeepEqual(role.Rules[0].ResourceNames, []string{"registry-pull"}) || !reflect.DeepEqual(role.Rules[0].Verbs, []string{"get"}) {
					t.Fatal("pull-secret read access must be scoped to the configured name")
				}
				if env(t, gw.Spec.Template.Spec.Containers[0], "PVCGW_AGENT_IMAGE_PULL_SECRETS").Value != "registry-pull" ||
					len(ds.Spec.Template.Spec.ImagePullSecrets) != 1 {
					t.Fatal("private images must work for both node and temporary agents")
				}
			}
			if preset == "ingress" {
				var ing networkingv1.Ingress
				find(t, docs, "Ingress", "-web", &ing)
				var web corev1.Service
				find(t, docs, "Service", "-web", &web)
				if ing.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name != web.Name || ing.Spec.TLS[0].SecretName != "pvctree-tls" {
					t.Fatal("Ingress must reference the rendered web service and existing TLS Secret")
				}
			}
		})
	}
}

func TestChartCustomWiring(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	docs := render(t, "--set", "fullnameOverride=files", "--set", "existingSecret=auth-store", "--set", "nodeAgent.port=9191", "--set", "nodeAgent.syncInterval=45s", "--set", "images.agent.digest="+digest)
	var gw appsv1.Deployment
	var ds appsv1.DaemonSet
	find(t, docs, "Deployment", "files-gateway", &gw)
	find(t, docs, "DaemonSet", "files-node-agent", &ds)
	g, a := gw.Spec.Template.Spec.Containers[0], ds.Spec.Template.Spec.Containers[0]
	if env(t, a, "PVCGW_GATEWAY_URL").Value != "http://files-gateway.storage-system:8080" ||
		env(t, g, "PVCGW_AGENT_PORT").Value != "9191" || env(t, a, "PVCGW_LISTEN").Value != ":9191" ||
		env(t, g, "PVCGW_NODE_SYNC_INTERVAL").Value != env(t, a, "PVCGW_FULL_SYNC_INTERVAL").Value {
		t.Fatal("agent and gateway routing or shared interval differ")
	}
	if a.Image != env(t, g, "PVCGW_AGENT_IMAGE").Value || !strings.HasSuffix(a.Image, "@"+digest) {
		t.Fatal("node and temporary agents must use the same pinned image")
	}
	for _, c := range []corev1.Container{g, a} {
		if env(t, c, "PVCGW_AGENT_TOKEN_SECRET").ValueFrom.SecretKeyRef.Name != "auth-store" {
			t.Fatal("Agent signing key is not taken from the existing Secret")
		}
	}
	if gw.Spec.Template.Spec.Volumes[0].Secret.SecretName != "auth-store" {
		t.Fatal("users.json is not mounted from the same Secret")
	}
	var policy networkingv1.NetworkPolicy
	find(t, docs, "NetworkPolicy", "-node-agent", &policy)
	if policy.Spec.Ingress[0].Ports[0].Port.IntVal != 9191 ||
		policy.Spec.Ingress[0].From[0].PodSelector.MatchLabels["app.kubernetes.io/instance"] != "storage" {
		t.Fatal("node NetworkPolicy must follow the configured port and release")
	}
}

func TestChartOptionalComponents(t *testing.T) {
	docs := render(t, "--set", "web.enabled=false,nodeAgent.enabled=false,rbac.create=false,gateway.serviceAccount.create=false,gateway.serviceAccount.name=external-gateway")
	if len(docs) != 2 {
		t.Fatalf("expected only gateway Deployment and Service, got %d objects", len(docs))
	}
	var gw appsv1.Deployment
	find(t, docs, "Deployment", "-gateway", &gw)
	if gw.Spec.Template.Spec.ServiceAccountName != "external-gateway" {
		t.Fatal("external ServiceAccount was not used")
	}
}

func TestChartRejectsInvalidValues(t *testing.T) {
	for _, values := range []string{
		"gateway.replicas=2", "existingSecret=", "nodeAgent.port=80", "nodeAgent.syncInterval=0s",
		"gateway.config.PVCGW_MODE=local", "nodeAgent.config.PVCGW_FULL_SYNC_INTERVAL=1s",
		"ingress.enabled=true", "web.enabled=false,ingress.enabled=true,ingress.host=pvctree.example.com",
		"gateway.serviceAccount.create=false", "nodeAgent.serviceAccount.create=false",
	} {
		t.Run(values, func(t *testing.T) {
			if out, err := helm(t, "template", "storage", "../pvctree", "--set", values); err == nil {
				t.Fatalf("invalid values accepted: %s\n%s", values, out)
			}
		})
	}
}
