package bootstrap_test

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"testing"
	"time"

	"sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/lifecycle"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/bootstrap"
)

var registrationTimeout = regexp.MustCompile(`(?m)^\s*registrationTimeout\s*=\s*time\.Minute \* (\d+)$`)

func coreRegistrationTimeout(t *testing.T) time.Duration {
	t.Helper()
	fn := runtime.FuncForPC(reflect.ValueOf(lifecycle.NewController).Pointer())
	file, _ := fn.FileLine(fn.Entry())
	path := filepath.Join(filepath.Dir(file), "liveness.go")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read core's source: %v", err)
	}
	m := registrationTimeout.FindAllSubmatch(src, -1)
	if len(m) != 1 {
		t.Fatalf("%s has %d lines like registrationTimeout = time.Minute * n, want 1: read core's timeout again", path, len(m))
	}
	minutes, err := strconv.Atoi(string(m[0][1]))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return time.Duration(minutes) * time.Minute
}

func TestTheTokenOutlivesCoreRegistrationTimeout(t *testing.T) {
	if core := coreRegistrationTimeout(t); bootstrap.TTL != 20*time.Minute || bootstrap.TTL <= core {
		t.Fatalf("TTL = %v; want 20m, longer than core's registration timeout of %v", bootstrap.TTL, core)
	}
}
