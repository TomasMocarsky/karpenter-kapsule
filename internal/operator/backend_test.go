package operator_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/credentials"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator/options"
)

const accessKey = "SCW0123456789ABCDEFG"

func selfManaged(t *testing.T, cluster string) *options.Options {
	t.Helper()
	dir := t.TempDir()
	for name, value := range map[string]string{"SCW_ACCESS_KEY": accessKey, "SCW_SECRET_KEY": "5e7a11ed-0000-4000-8000-00000000beef"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return &options.Options{ClusterName: cluster, Backend: options.BackendSelfManaged, CredentialsDir: dir}
}

func TestNewOperatorNeedsTheKeyFiles(t *testing.T) {
	opts := selfManaged(t, "prod")
	_, op, err := operator.NewOperator(opts.ToContext(context.Background()), coreOperator(kubeSystem))
	if err != nil {
		t.Fatalf("NewOperator: %v", err)
	}
	if key, ok := op.Client.GetAccessKey(); !ok || key != accessKey {
		t.Fatal("the Scaleway client does not carry the key from the files")
	}
	opts.CredentialsDir = t.TempDir()
	if _, op, err := operator.NewOperator(opts.ToContext(context.Background()), coreOperator(kubeSystem)); !errors.Is(err, credentials.ErrKeyFile) || op != nil {
		t.Fatalf("NewOperator without key files = %+v, %v; want ErrKeyFile", op, err)
	}
}
