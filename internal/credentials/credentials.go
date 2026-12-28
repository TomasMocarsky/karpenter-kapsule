package credentials

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/scaleway/scaleway-sdk-go/scw"
	"github.com/scaleway/scaleway-sdk-go/validation"
)

var ErrKeyFile = errors.New("a file of the Scaleway API key is missing or holds no valid key")

func Load(dir string) (scw.ClientOption, error) {
	access, err := read(dir, "SCW_ACCESS_KEY", validation.IsAccessKey)
	if err != nil {
		return nil, err
	}
	secret, err := read(dir, "SCW_SECRET_KEY", validation.IsSecretKey)
	if err != nil {
		return nil, err
	}
	return scw.WithAuth(access, secret), nil
}

func read(dir, name string, valid func(string) bool) (string, error) {
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(filepath.Clean(path))
	key := strings.TrimSpace(string(data))
	if err != nil || !valid(key) {
		return "", fmt.Errorf("%w: %s", ErrKeyFile, path)
	}
	return key, nil
}
