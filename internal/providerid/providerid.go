package providerid

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
)

const (
	prefix     = "scaleway://instance/"
	previewMax = 96
)

const ZonePattern = `^[a-z]{2}-[a-z]{3}-[1-9]$`

var ErrInvalid = errors.New("invalid providerID")

var literal = regexp.MustCompile(`^scaleway://instance/([^/]+)/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)

var zoneSyntax = regexp.MustCompile(ZonePattern)

func Build(zone, serverID string) (string, error) {
	id := prefix + zone + "/" + serverID
	if _, _, err := Parse(id); err != nil {
		return "", err
	}
	return id, nil
}

func Parse(providerID string) (zone, serverID string, err error) {
	m := literal.FindStringSubmatch(providerID)
	if len(m) != 3 || !zoneSyntax.MatchString(m[1]) {
		return "", "", fmt.Errorf("%w %s", ErrInvalid, preview(providerID))
	}
	return m[1], m[2], nil
}

func preview(s string) string {
	if len(s) > previewMax {
		s = s[:previewMax]
	}
	q := strconv.QuoteToASCII(s)
	if len(q) > previewMax {
		return q[:previewMax] + "..."
	}
	return q
}
