package userdata

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/ownership"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/providerid"
)

const (
	ZoneMaxLength   = 16
	ImageMaxLength  = 64
	ImagePattern    = `^([a-z0-9]+(_[a-z0-9]+)*|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`
	UUIDMaxLength   = 36
	UUIDPattern     = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	MaxTags         = 32
	MinRootVolumeGB = 20
	MaxRootVolumeGB = 10000
	maxCABytes      = 64 << 10
)

var (
	ErrInvalidParams = errors.New("invalid join parameters")
	ErrInvalidClass  = errors.New("invalid NodeClass")
)

var (
	zoneSyntax    = regexp.MustCompile(providerid.ZonePattern)
	imageSyntax   = regexp.MustCompile(ImagePattern)
	uuidSyntax    = regexp.MustCompile(UUIDPattern)
	tokenSyntax   = regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}$`)
	versionSyntax = regexp.MustCompile(`^1\.(0|[1-9]\d{0,2})\.(0|[1-9]\d{0,3})$`)
)

func ValidateClass(spec v1alpha1.ScalewayNodeClassSpec) error {
	var problems []error
	check := func(ok bool, field, rule string) {
		if !ok {
			problems = append(problems, fmt.Errorf("spec.%s %s", field, rule))
		}
	}
	check(len(spec.Zone) <= ZoneMaxLength && zoneSyntax.MatchString(spec.Zone), "zone", "must be a Scaleway zone such as fr-par-1")
	check(len(spec.Image) <= ImageMaxLength && imageSyntax.MatchString(spec.Image), "image", "must be a Marketplace label or an image UUID")
	check(validUUID(string(spec.SecurityGroupID)), "securityGroupID", "must be a lower-case UUID")
	check(validUUID(string(spec.PrivateNetworkID)), "privateNetworkID", "must be a lower-case UUID")
	check(!spec.PublicIP, "publicIP", "must not be true: nodes get no public IPv4 address")
	check(spec.RootVolume.SizeGB >= MinRootVolumeGB && spec.RootVolume.SizeGB <= MaxRootVolumeGB, "rootVolume.sizeGB", "must be from 20 to 10000")
	check(spec.Bootstrap.Type == "" || spec.Bootstrap.Type == v1alpha1.BootstrapKubeadm, "bootstrap.type", "must be kubeadm")
	check(len(spec.Tags) <= MaxTags, "tags", "must hold at most 32 tags")
	for i, tag := range spec.Tags {
		if err := ownership.CheckClassTag(string(tag)); err != nil {
			problems = append(problems, fmt.Errorf("spec.tags[%d]: %w", i, err))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%w: %w", ErrInvalidClass, errors.Join(problems...))
	}
	return nil
}

func validate(p JoinParams) error {
	var problems []error
	if !validEndpoint(p.Endpoint) {
		problems = append(problems, errors.New("endpoint must be host:port with a DNS name or an IP address and a port from 1 to 65535"))
	}
	if !validCA(p.CACert) {
		problems = append(problems, errors.New("caCert must hold PEM CA certificates and nothing else"))
	}
	if !tokenSyntax.MatchString(p.Token.Value()) {
		problems = append(problems, errors.New("token must match [a-z0-9]{6}.[a-z0-9]{16}"))
	}
	if _, _, err := providerid.Parse(p.ProviderID); err != nil {
		problems = append(problems, fmt.Errorf("providerID: %w", err))
	}
	if !versionSyntax.MatchString(p.KubeVersion) {
		problems = append(problems, errors.New("kubeVersion must be 1.<minor>.<patch>"))
	}
	if len(problems) > 0 {
		return fmt.Errorf("%w: %w", ErrInvalidParams, errors.Join(problems...))
	}
	return nil
}

func minorOf(version string) (string, error) {
	m := versionSyntax.FindStringSubmatch(version)
	if m == nil {
		return "", fmt.Errorf("%w: kubeVersion must be 1.<minor>.<patch>", ErrInvalidParams)
	}
	return "1." + m[1], nil
}

func validUUID(s string) bool {
	return len(s) <= UUIDMaxLength && uuidSyntax.MatchString(s)
}

func validEndpoint(endpoint string) bool {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || net.JoinHostPort(host, port) != endpoint {
		return false
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return false
	}
	return net.ParseIP(host) != nil || len(validation.IsDNS1123Subdomain(host)) == 0
}

func validCA(data []byte) bool {
	if len(data) > maxCABytes {
		return false
	}
	var certs []byte
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if block.Type != "CERTIFICATE" {
			return false
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA {
			return false
		}
		certs = append(certs, pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: block.Bytes})...)
	}
	return len(certs) > 0 && bytes.Equal(withoutSpace(data), withoutSpace(certs))
}

func withoutSpace(data []byte) []byte {
	return bytes.Join(bytes.Fields(data), nil)
}
