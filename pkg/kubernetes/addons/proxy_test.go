package addons

import (
	"testing"

	"github.com/chalkos-dev/chalkos-k8s/pkg/kubernetes"
)

func TestExternalServiceRouting(t *testing.T) {
	c, err := kubernetes.ReadCluster("testdata/ipv4/cluster.json")
	if err != nil {
		t.Fatal(err)
	}
	c.DisableKubeProxy = true
	c.Images.KubeProxy, c.Images.Flannel, c.Flannel = "", "", nil
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	objects, err := Render(c)
	if err != nil {
		t.Fatal(err)
	}
	var dns, rbac bool
	for _, obj := range objects {
		meta := obj["metadata"].(map[string]any)
		if meta["name"] == "kube-proxy" || obj["kind"] == "DaemonSet" {
			t.Fatal("external CNI must own the datapath")
		}
		dns = dns || (obj["kind"] == "Deployment" && meta["name"] == "coredns")
		rbac = rbac || (obj["kind"] == "ClusterRoleBinding" && meta["name"] == "chalkos:cluster-admins")
	}
	if !dns || !rbac {
		t.Fatal("missing CoreDNS or bootstrap RBAC")
	}
}
