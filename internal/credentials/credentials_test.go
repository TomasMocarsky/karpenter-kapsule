package credentials_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scaleway/scaleway-sdk-go/scw"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/credentials"
)

const (
	accessKey = "SCW0123456789ABCDEFG"
	secretKey = "5e7a11ed-0000-4000-8000-00000000beef"
	accessEnv = "SCW_ACCESS_KEY"
	secretEnv = "SCW_SECRET_KEY"
)

func folder(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

func TestTheKeyComesFromTheTwoFiles(t *testing.T) {
	t.Setenv(accessEnv, "SCWENVENVENVENVENVEN")
	t.Setenv(secretEnv, "00000000-0000-4000-8000-000000000000")
	for name, tail := range map[string]string{"plain": "", "with a line end": "\n"} {
		t.Run(name, func(t *testing.T) {
			option, err := credentials.Load(folder(t, map[string]string{accessEnv: accessKey + tail, secretEnv: secretKey + tail}))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			client, err := scw.NewClient(option)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			access, hasAccess := client.GetAccessKey()
			secret, hasSecret := client.GetSecretKey()
			if !hasAccess || !hasSecret || access != accessKey || secret != secretKey {
				t.Fatal("the client does not carry the key from the files")
			}
		})
	}
}

func TestABrokenKeyFileEndsTheStartWithoutItsContent(t *testing.T) {
	const marker = "5e7a11ed"
	cases := []struct {
		name  string
		files map[string]string
		bad   string
	}{
		{name: "no files", files: nil, bad: accessEnv},
		{name: "no secret key", files: map[string]string{accessEnv: accessKey}, bad: secretEnv},
		{name: "no access key", files: map[string]string{secretEnv: secretKey}, bad: accessEnv},
		{name: "empty secret key", files: map[string]string{accessEnv: accessKey, secretEnv: ""}, bad: secretEnv},
		{name: "secret key of spaces", files: map[string]string{accessEnv: accessKey, secretEnv: " \n"}, bad: secretEnv},
		{name: "secret key is no UUID", files: map[string]string{accessEnv: accessKey, secretEnv: marker + "-short"}, bad: secretEnv},
		{name: "keys swapped", files: map[string]string{accessEnv: secretKey, secretEnv: accessKey}, bad: accessEnv},
		{name: "two secret keys", files: map[string]string{accessEnv: accessKey, secretEnv: secretKey + "\n" + secretKey}, bad: secretEnv},
	}
	t.Setenv(accessEnv, accessKey)
	t.Setenv(secretEnv, secretKey)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := folder(t, tc.files)
			option, err := credentials.Load(dir)
			if !errors.Is(err, credentials.ErrKeyFile) || option != nil {
				t.Fatalf("Load = %v, want ErrKeyFile", err)
			}
			if !strings.Contains(err.Error(), filepath.Join(dir, tc.bad)) {
				t.Errorf("%q does not name the broken file %s", err, tc.bad)
			}
			if strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), accessKey) {
				t.Errorf("%q shows content of a key file", err)
			}
		})
	}
	if _, err := credentials.Load(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, credentials.ErrKeyFile) {
		t.Fatalf("Load of a missing folder = %v, want ErrKeyFile", err)
	}
}
