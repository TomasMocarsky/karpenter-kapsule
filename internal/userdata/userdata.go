package userdata

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	clientcmdv1 "k8s.io/client-go/tools/clientcmd/api/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/yaml"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/bootstrap"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/catalog"
)

const (
	ContainerdVersion = "2.2.1-0ubuntu1~24.04.4"
	debRevision       = "-1.1"
	aptRetries        = "Acquire::Retries=5"
	header            = "#cloud-config\n"
	repoBase          = "https://pkgs.k8s.io/core:/stable:/v"
	keyring           = "/etc/apt/keyrings/kubernetes-apt-keyring.asc"
	sourcesPath       = "/etc/apt/sources.list.d/kubernetes.list"
	modulesPath       = "/etc/modules-load.d/k8s.conf"
	sysctlPath        = "/etc/sysctl.d/k8s.conf"
	containerdPath    = "/etc/containerd/config.toml"
	discoveryPath     = "/etc/kubernetes/discovery.conf"
	joinPath          = "/etc/kubernetes/kubeadm-join.yaml"
	patchDir          = "/etc/kubernetes/patches"
	patchPath         = patchDir + "/kubeletconfiguration+merge.yaml"
	public            = "0644"
	private           = "0600"
	modules           = "overlay\nbr_netfilter\n"
	sysctl            = "net.bridge.bridge-nf-call-iptables = 1\nnet.bridge.bridge-nf-call-ip6tables = 1\nnet.ipv4.ip_forward = 1\n"
	containerdConfig  = "version = 3\n\n[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]\n  SystemdCgroup = true\n"
)

type JoinParams struct {
	Endpoint    string
	CACert      []byte
	Token       bootstrap.Token
	ProviderID  string
	Reservation catalog.Reservation
	KubeVersion string
}

type cloudConfig struct {
	WriteFiles []file     `json:"write_files"`
	RunCmd     [][]string `json:"runcmd"`
}

type file struct {
	Path        string `json:"path"`
	Permissions string `json:"permissions"`
	Content     string `json:"content"`
}

type joinConfiguration struct {
	APIVersion       string           `json:"apiVersion"`
	Kind             string           `json:"kind"`
	Discovery        joinDiscovery    `json:"discovery"`
	NodeRegistration nodeRegistration `json:"nodeRegistration"`
	Patches          patches          `json:"patches"`
}

type joinDiscovery struct {
	File              discoveryFile `json:"file"`
	TLSBootstrapToken string        `json:"tlsBootstrapToken"`
}

type discoveryFile struct {
	KubeConfigPath string `json:"kubeConfigPath"`
}

type nodeRegistration struct {
	Taints           []corev1.Taint `json:"taints"`
	KubeletExtraArgs []arg          `json:"kubeletExtraArgs"`
}

type arg struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type patches struct {
	Directory string `json:"directory"`
}

type kubeletConfiguration struct {
	APIVersion     string            `json:"apiVersion"`
	Kind           string            `json:"kind"`
	ProviderID     string            `json:"providerID"`
	KubeReserved   map[string]string `json:"kubeReserved"`
	SystemReserved map[string]string `json:"systemReserved"`
	EvictionHard   map[string]string `json:"evictionHard"`
}

func Render(p JoinParams) ([]byte, error) {
	if err := validate(p); err != nil {
		return nil, err
	}
	return render(p)
}

func render(p JoinParams) ([]byte, error) {
	minor, err := minorOf(p.KubeVersion)
	if err != nil {
		return nil, err
	}
	repo := repoBase + minor + "/deb/"
	discovery, err := yaml.Marshal(discoveryConfig(p))
	if err != nil {
		return nil, fmt.Errorf("marshal the discovery kubeconfig: %w", err)
	}
	join, err := yaml.Marshal(joinConfig(p))
	if err != nil {
		return nil, fmt.Errorf("marshal the kubeadm join config: %w", err)
	}
	patch, err := yaml.Marshal(kubeletPatch(p))
	if err != nil {
		return nil, fmt.Errorf("marshal the kubelet patch: %w", err)
	}
	out, err := yaml.Marshal(cloudConfig{
		WriteFiles: []file{
			{Path: modulesPath, Permissions: public, Content: modules},
			{Path: sysctlPath, Permissions: public, Content: sysctl},
			{Path: containerdPath, Permissions: public, Content: containerdConfig},
			{Path: sourcesPath, Permissions: public, Content: "deb [signed-by=" + keyring + "] " + repo + " /\n"},
			{Path: discoveryPath, Permissions: private, Content: string(discovery)},
			{Path: joinPath, Permissions: private, Content: string(join)},
			{Path: patchPath, Permissions: private, Content: string(patch)},
		},
		RunCmd: commands(repo, p.KubeVersion+debRevision),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal the cloud-config: %w", err)
	}
	return append([]byte(header), out...), nil
}

func discoveryConfig(p JoinParams) clientcmdv1.Config {
	return clientcmdv1.Config{
		APIVersion: "v1",
		Kind:       "Config",
		Clusters:   []clientcmdv1.NamedCluster{{Cluster: clientcmdv1.Cluster{Server: "https://" + p.Endpoint, CertificateAuthorityData: p.CACert}}},
	}
}

func joinConfig(p JoinParams) joinConfiguration {
	return joinConfiguration{
		APIVersion: "kubeadm.k8s.io/v1beta4",
		Kind:       "JoinConfiguration",
		Discovery: joinDiscovery{
			File:              discoveryFile{KubeConfigPath: discoveryPath},
			TLSBootstrapToken: p.Token.Value(),
		},
		NodeRegistration: nodeRegistration{
			Taints:           []corev1.Taint{karpv1.UnregisteredNoExecuteTaint},
			KubeletExtraArgs: []arg{{Name: "cloud-provider", Value: "external"}},
		},
		Patches: patches{Directory: patchDir},
	}
}

func kubeletPatch(p JoinParams) kubeletConfiguration {
	return kubeletConfiguration{
		APIVersion:     "kubelet.config.k8s.io/v1beta1",
		Kind:           "KubeletConfiguration",
		ProviderID:     p.ProviderID,
		KubeReserved:   quantities(p.Reservation.KubeReserved),
		SystemReserved: quantities(p.Reservation.SystemReserved),
		EvictionHard:   p.Reservation.EvictionHard(),
	}
}

func quantities(list corev1.ResourceList) map[string]string {
	out := make(map[string]string, len(list))
	for name, q := range list {
		out[string(name)] = q.String()
	}
	return out
}

func commands(repo, pin string) [][]string {
	return [][]string{
		{"set", "-e"},
		{"modprobe", "overlay"},
		{"modprobe", "br_netfilter"},
		{"sysctl", "--system"},
		{"curl", "-fsSL", "--retry", "5", "--retry-connrefused", "--max-time", "30", "--proto", "=https", "--proto-redir", "=https", "-o", keyring, repo + "Release.key"},
		{"apt-get", "update", "-o", aptRetries},
		{"env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "-o", aptRetries, "-o", "DPkg::Lock::Timeout=300", "-o", "Dpkg::Options::=--force-confold", "kubelet=" + pin, "kubeadm=" + pin, "containerd=" + ContainerdVersion},
		{"apt-mark", "hold", "kubelet", "kubeadm", "containerd"},
		{"systemctl", "restart", "containerd"},
		{"kubeadm", "join", "--config", joinPath},
	}
}
