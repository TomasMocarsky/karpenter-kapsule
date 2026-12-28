package options

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/scaleway/scaleway-sdk-go/validation"
	labels "k8s.io/apimachinery/pkg/util/validation"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/utils/env"
)

const (
	BackendKapsule     = "kapsule"
	BackendSelfManaged = "self-managed"
	debugEnv           = "SCW_DEBUG"
)

var (
	ErrNoClusterName  = errors.New("--cluster-name (CLUSTER_NAME) is required")
	ErrClusterName    = errors.New("--cluster-name (CLUSTER_NAME) must be a Kubernetes label value of at most 63 characters")
	ErrProjectID      = errors.New("--project-id (SCALEWAY_PROJECT_ID) must be the lower-case UUID of the cluster's Scaleway Project")
	ErrBackend        = errors.New("--backend is required: " + BackendKapsule + " or " + BackendSelfManaged)
	ErrClusterID      = errors.New("--cluster-id must be the lower-case UUID of the Kapsule cluster, without its region")
	ErrRegion         = errors.New("--region must be the region of the Kapsule cluster, such as fr-par")
	ErrKapsuleOnly    = errors.New("--cluster-id and --region belong to --backend=" + BackendKapsule)
	ErrCredentialsDir = errors.New("--credentials-dir must be the absolute path of the folder with the Scaleway API key files")
	ErrDebugEnv       = errors.New(debugEnv + " is set: the SDK debug log would print request bodies, user data and join tokens included; unset it")
	ErrUnknownGate    = errors.New("unknown Scaleway feature gate")
	ErrBadGateValue   = errors.New("a Scaleway feature gate needs Name=true or Name=false")
)

var gateSetters = map[string]func(*FeatureGates, bool){
	"IPv6": func(g *FeatureGates, on bool) { g.IPv6 = on },
}

func init() {
	coreoptions.Injectables = append(coreoptions.Injectables, &Options{})
}

type FeatureGates struct {
	IPv6 bool
}

type Options struct {
	ClusterName    string
	ProjectID      string
	Backend        string
	ClusterID      string
	Region         string
	CredentialsDir string
	FeatureGates   FeatureGates
	gates          string
}

type optionsKey struct{}

func (o *Options) AddFlags(fs *coreoptions.FlagSet) {
	fs.StringVar(&o.ClusterName, "cluster-name", env.WithDefaultString("CLUSTER_NAME", ""), "Name of the cluster whose nodes this controller manages; required.")
	fs.StringVar(&o.ProjectID, "project-id", env.WithDefaultString("SCALEWAY_PROJECT_ID", ""), "UUID of the Scaleway Project that holds this cluster's servers; required.")
	fs.StringVar(&o.Backend, "backend", "", "What the nodes are: "+BackendKapsule+" or "+BackendSelfManaged+"; required.")
	fs.StringVar(&o.ClusterID, "cluster-id", "", "UUID of the Kapsule cluster; required for "+BackendKapsule+".")
	fs.StringVar(&o.Region, "region", "", "Region of the Kapsule cluster; required for "+BackendKapsule+".")
	fs.StringVar(&o.CredentialsDir, "credentials-dir", "", "Folder with the two files of the Scaleway API key; required.")
	fs.StringVar(&o.gates, "scaleway-feature-gates", env.WithDefaultString("SCALEWAY_FEATURE_GATES", ""), "Scaleway feature gates as Name=bool pairs separated by commas. Known gates: IPv6 (default false).")
}

func (o *Options) Parse(fs *coreoptions.FlagSet, args ...string) error {
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse Scaleway flags: %w", err)
	}
	gates, err := parseGates(o.gates)
	if err != nil {
		return err
	}
	o.FeatureGates = gates
	return o.Validate()
}

func (o *Options) Validate() error {
	if strings.TrimSpace(o.ClusterName) == "" {
		return ErrNoClusterName
	}
	if len(labels.IsValidLabelValue(o.ClusterName)) > 0 {
		return ErrClusterName
	}
	if !validation.IsUUID(o.ProjectID) || o.ProjectID != strings.ToLower(o.ProjectID) {
		return ErrProjectID
	}
	if _, set := os.LookupEnv(debugEnv); set {
		return ErrDebugEnv
	}
	if !filepath.IsAbs(o.CredentialsDir) {
		return ErrCredentialsDir
	}
	return o.validateBackend()
}

func (o *Options) validateBackend() error {
	switch o.Backend {
	case BackendSelfManaged:
		if o.ClusterID != "" || o.Region != "" {
			return ErrKapsuleOnly
		}
	case BackendKapsule:
		if !validation.IsUUID(o.ClusterID) || o.ClusterID != strings.ToLower(o.ClusterID) {
			return ErrClusterID
		}
		if !validation.IsRegion(o.Region) {
			return ErrRegion
		}
	default:
		return ErrBackend
	}
	return nil
}

func (o *Options) ToContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, optionsKey{}, o)
}

func FromContext(ctx context.Context) *Options {
	if o, ok := ctx.Value(optionsKey{}).(*Options); ok {
		return o
	}
	return nil
}

func parseGates(raw string) (FeatureGates, error) {
	var gates FeatureGates
	for pair := range strings.SplitSeq(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		name, value, hasValue := strings.Cut(pair, "=")
		set, known := gateSetters[strings.TrimSpace(name)]
		if !known {
			return FeatureGates{}, fmt.Errorf("%w %q; known gates: IPv6", ErrUnknownGate, name)
		}
		on, err := strconv.ParseBool(strings.TrimSpace(value))
		if !hasValue || err != nil {
			return FeatureGates{}, fmt.Errorf("%w, got %q", ErrBadGateValue, pair)
		}
		set(&gates, on)
	}
	return gates, nil
}
