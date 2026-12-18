// Package units holds the commands of the k8s flavor's units besides the preparation: the
// control plane's ports and etcd's directory, containerd's settings and registry hosts, and the
// kubelet's registry credentials, each read from the node's documents below chalkos's runtime
// directory.
package units

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"

	k8s "github.com/chalkos-dev/chalkos-k8s/pkg/kubernetes"
	"github.com/chalkos-dev/chalkos-k8s/pkg/kubernetes/clusterregistry"
	"github.com/chalkos-dev/chalkos-k8s/pkg/kubernetes/credprovider"
	"github.com/chalkos-dev/chalkos-k8s/pkg/kubernetes/translate"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/imageref"
	"github.com/chalkos-dev/chalkos/pkg/nodetrust"
	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// Paths of the running node the units' commands read and write.
const (
	// RunDir is chalkos's runtime directory, which holds the node's documents for its services.
	RunDir = "/run/chalkos"
	// EtcdDir holds etcd's data on a control plane.
	EtcdDir = "/var/lib/etcd"
	// CertsDir is containerd's config_path, which holds a directory with a hosts.toml per
	// registry.
	CertsDir = "/run/containerd/certs.d"
)

// ControlPlaneTable is the nftables table, of the inet family, that marks the control plane's
// ports on a control plane.
const ControlPlaneTable = "k8s-controlplane"

// ParseMark reads a packet mark bit as nft takes it, such as 0x02000000.
func ParseMark(s string) (string, error) {
	n, err := strconv.ParseUint(s, 0, 32)
	if err != nil || n == 0 || n&(n-1) != 0 {
		return "", fmt.Errorf("takes a packet mark bit such as 0x02000000, not %q", s)
	}
	return fmt.Sprintf("0x%08x", n), nil
}

// controlPlaneRuleset is the table, replaced in one transaction, that marks TCP to 6443, 2379
// and 2380 with mark. Its input chain runs before the firewall's and first clears the mark, so
// only this rule sets it; its clear chain runs after the firewall's, so the mark never outlives
// it.
func controlPlaneRuleset(mark string) string {
	clear := fmt.Sprintf("meta mark & %[1]s == %[1]s meta mark set meta mark ^ %[1]s", mark)
	return fmt.Sprintf(`table inet %[1]s
delete table inet %[1]s
table inet %[1]s {
  chain input {
    type filter hook input priority filter - 1; policy accept;
    %[2]s
    tcp dport { 6443, 2379, 2380 } meta mark set meta mark | %[3]s
  }
  chain clear {
    type filter hook input priority filter + 1; policy accept;
    %[2]s
  }
}
`, ControlPlaneTable, clear, mark)
}

// ControlPlane makes etcdDir, readable by root alone, when the node's Node document below runDir
// makes it a control plane. With a mark, the firewall's, it also loads the table that marks the
// control plane's ports on a control plane, and deletes the table on any other node. The NixOS
// firewall drops what its own input chain does not accept, whatever other tables do, so the
// table only marks the ports and the firewall accepts what carries the mark (see
// modules/k8s/firewall.nix). Reloading the firewall leaves the table alone.
func ControlPlane(ctx context.Context, r tool.Runner, runDir, etcdDir, mark string) error {
	docs, err := slot.ReadRuntime(runDir)
	if err != nil {
		return err
	}
	isControlPlane := translate.NodeType(docs) == k8s.KindControlPlane
	if isControlPlane {
		if err := os.MkdirAll(filepath.Dir(etcdDir), 0o755); err != nil {
			return err
		}
		if err := os.Mkdir(etcdDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := os.Chmod(etcdDir, 0o700); err != nil {
			return err
		}
	}
	if mark == "" {
		return nil
	}
	if isControlPlane {
		_, err := r.Exec(ctx, tool.Cmd{Name: "nft", Args: []string{"-f", "-"}, Stdin: []byte(controlPlaneRuleset(mark))})
		return err
	}
	// A node that has no table keeps none.
	if _, err := r.Exec(ctx, tool.Cmd{Name: "nft", Args: []string{"list", "table", "inet", ControlPlaneTable}, Quiet: true}); err != nil {
		return nil
	}
	_, err = tool.Run(ctx, r, "nft", "delete", "table", "inet", ControlPlaneTable)
	return err
}

// clientFile is the node's certificate chain and key that containerd presents to the cluster
// registry's endpoints, below containerd's config_path, readable by root alone. containerd verifies
// the endpoints' node certificates by the cluster CAs of the node's trust, which chalkd keeps
// current, and reads both files again for every pull.
const clientFile = "k8s-registry-client.pem"

// registryFiles returns paths relative to containerd's config_path. Cluster endpoints
// precede other mirrors and use the node credential when available.
func registryFiles(runDir, dir string, client bool) (map[string]string, error) {
	docs, err := slot.ReadRuntime(runDir)
	if err != nil {
		return nil, err
	}
	r, err := config.RegistriesOf(docs, nil)
	if err != nil {
		return nil, err
	}
	cluster, ok, err := translate.ClusterRegistry(docs)
	if err != nil {
		return nil, err
	}
	first := map[string][]config.HostEndpoint{}
	if ok {
		e := config.HostEndpoint{OverridePath: true, CA: filepath.Join(nodetrust.Dir, nodetrust.ClusterCAFile)}
		if client {
			e.Client = filepath.Join(dir, clientFile)
		}
		for host, urls := range cluster.MirrorURLs(clusterregistry.Addrs(config.StaticAddresses(docs))) {
			for _, u := range urls {
				e.URL = u
				first[host] = append(first[host], e)
			}
		}
	}
	files := map[string]string{}
	for host, hosts := range r.HostsTOML(first) {
		files[filepath.Join(host, "hosts.toml")] = hosts
	}
	for _, login := range r.Logins {
		if login.Insecure || login.CA == "" {
			continue
		}
		host, _ := imageref.RegistryHost(login.Host) // Already checked by RegistriesOf.
		if host == imageref.DockerHub {
			host = "docker.io"
		}
		if host == "_default" {
			return nil, fmt.Errorf("registry %q cannot have a host-specific CA", host)
		}
		ca := filepath.Join(nodetrust.Dir, nodetrust.ClusterCAFile)
		if login.CA != config.CAFromCluster {
			ca = "ca.crt"
			files[filepath.Join(host, ca)] = login.CA
		}
		// Root settings apply to the server. Each mirror retains its own trust.
		path := filepath.Join(host, "hosts.toml")
		files[path] = fmt.Sprintf("ca = %q\n", ca) + files[path]
	}
	return files, nil
}

// nodeCredential is the node's certificate chain and key from credentials, a unit's
// $CREDENTIALS_DIRECTORY granted the pseudo-material node, in one PEM file; empty before the node
// holds a certificate.
func nodeCredential(credentials string) ([]byte, error) {
	var pem []byte
	for _, name := range []string{nodetrust.CertificateCredential, nodetrust.KeyCredential} {
		data, err := os.ReadFile(filepath.Join(credentials, name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		pem = append(pem, data...)
	}
	return pem, nil
}

// RegistryMirrors writes containerd's hosts.toml files from the node's documents below runDir to
// dir, and the node's credential from credentials, which containerd presents to the cluster
// registry. The files go to a new directory next to dir that is swapped in for dir in one rename,
// so containerd never reads a mix of two configs nor finds none; a document that cannot be read
// leaves dir as it was.
func RegistryMirrors(runDir, dir, credentials string) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, "."+filepath.Base(dir)+".")
	if err != nil {
		return err
	}
	// After the swap, tmp holds the old files.
	defer os.RemoveAll(tmp)
	client, err := nodeCredential(credentials)
	if err != nil {
		return err
	}
	files, err := registryFiles(runDir, dir, client != nil)
	if err != nil {
		return err
	}
	if client != nil {
		if err := os.WriteFile(filepath.Join(tmp, clientFile), client, 0o600); err != nil {
			return err
		}
	}
	for name, contents := range files {
		if !filepath.IsLocal(name) || filepath.Dir(name) == "." {
			return fmt.Errorf("invalid registry file path %q", name)
		}
		path := filepath.Join(tmp, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			return err
		}
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	err = unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, dir, unix.RENAME_EXCHANGE)
	if errors.Is(err, unix.ENOENT) {
		return os.Rename(tmp, dir)
	}
	if err != nil {
		return &os.LinkError{Op: "exchange", Old: tmp, New: dir, Err: err}
	}
	return nil
}

// ContainerdConfig writes the containerd settings that come from the node's Cluster document
// below runDir to file, which containerd's config imports: the pod sandbox's image. Without a
// Cluster document the file sets nothing, and containerd keeps its own sandbox image.
func ContainerdConfig(runDir, file string) error {
	docs, err := slot.ReadRuntime(runDir)
	if err != nil {
		return err
	}
	pause, err := translate.SandboxImage(docs)
	if err != nil {
		return err
	}
	// containerd refuses an imported file of a newer version than its own config's, which
	// containerd.nix sets to 4.
	text := "version = 4\n"
	if pause != "" {
		text += fmt.Sprintf("\n[plugins.\"io.containerd.cri.v1.images\".pinned_images]\n  sandbox = %q\n", pause)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return atomicfile.WriteFile(file, []byte(text), 0o644)
}

// RegistryCredentials writes the kubelet's credential provider files into dir from the node's
// Registry documents below runDir, with the passwords among the unit's credentials, which systemd
// loads into the directory credentials: the unit is granted the Registry kind. The provider is
// this program, chalkos-k8s credential-provider.
func RegistryCredentials(runDir, credentials, dir string) error {
	docs, err := slot.ReadRuntime(runDir)
	if err != nil {
		return err
	}
	r, err := config.RegistriesOf(docs, slot.CredentialSecrets(credentials))
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logins := make([]credprovider.Login, len(r.Logins))
	for i, l := range r.Logins {
		logins[i] = credprovider.Login{Host: l.Host, Username: l.Username, Password: l.Password}
	}
	return credprovider.Write(dir, filepath.Dir(exe), logins)
}
