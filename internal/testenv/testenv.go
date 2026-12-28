package testenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/karpenter/pkg/apis"
	"sigs.k8s.io/yaml"
)

const (
	nodeClassCRDPath = "config/crd/bases/autoscaling.pepecloud.io_scalewaynodeclasses.yaml"
	kapsuleCRDPath   = "config/crd/bases/autoscaling.pepecloud.io_kapsulenodeclasses.yaml"
	assetsEnv        = "KUBEBUILDER_ASSETS"
)

var ErrNoAssets = errors.New("envtest binaries not found: run make setup-envtest or set " + assetsEnv)

type Environment struct {
	envtest.Environment
	Client client.Client
}

func ScalewayNodeClassCRD() (*apiextensionsv1.CustomResourceDefinition, error) {
	return readCRD(nodeClassCRDPath)
}

func KapsuleNodeClassCRD() (*apiextensionsv1.CustomResourceDefinition, error) {
	return readCRD(kapsuleCRDPath)
}

func readCRD(path string) (*apiextensionsv1.CustomResourceDefinition, error) {
	root, err := ModuleRoot()
	if err != nil {
		return nil, err
	}
	data, err := fs.ReadFile(os.DirFS(root), path)
	if err != nil {
		return nil, fmt.Errorf("read a CRD: %w", err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.UnmarshalStrict(data, crd); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return crd, nil
}

func CRDs() ([]*apiextensionsv1.CustomResourceDefinition, error) {
	crds := append([]*apiextensionsv1.CustomResourceDefinition{}, apis.CRDs...)
	for _, path := range []string{nodeClassCRDPath, kapsuleCRDPath} {
		crd, err := readCRD(path)
		if err != nil {
			return nil, err
		}
		crds = append(crds, crd)
	}
	return crds, nil
}

func Start() (*Environment, error) {
	if err := ensureAssets(); err != nil {
		return nil, err
	}
	crds, err := CRDs()
	if err != nil {
		return nil, err
	}
	env := &Environment{Environment: envtest.Environment{Scheme: scheme.Scheme, CRDs: crds}}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	if err != nil {
		return nil, fmt.Errorf("start envtest: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("envtest client: %w", err), env.Stop())
	}
	env.Client = c
	return env, nil
}

func ModuleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("working directory: %w", err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod above the working directory")
		}
		dir = parent
	}
}

func ensureAssets() error {
	if os.Getenv(assetsEnv) != "" {
		return nil
	}
	root, err := ModuleRoot()
	if err != nil {
		return err
	}
	matches, err := filepath.Glob(filepath.Join(root, "bin", "k8s", "*-"+runtime.GOOS+"-"+runtime.GOARCH))
	if err != nil {
		return fmt.Errorf("find envtest binaries: %w", err)
	}
	newest, err := NewestAssets(matches)
	if err != nil {
		return err
	}
	if err := os.Setenv(assetsEnv, newest); err != nil {
		return fmt.Errorf("set %s: %w", assetsEnv, err)
	}
	return nil
}

func NewestAssets(paths []string) (string, error) {
	var newest string
	var newestVersion *version.Version
	for _, path := range paths {
		name, _, _ := strings.Cut(filepath.Base(path), "-")
		v, err := version.ParseGeneric(name)
		if err != nil {
			continue
		}
		if newestVersion == nil || newestVersion.LessThan(v) {
			newest, newestVersion = path, v
		}
	}
	if newestVersion == nil {
		return "", ErrNoAssets
	}
	return newest, nil
}
