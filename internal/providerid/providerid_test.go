package providerid_test

import (
	"errors"
	"strings"
	"testing"
	"unicode"

	"github.com/scaleway/scaleway-sdk-go/scw"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/providerid"
)

const serverID = "0b8c1b8e-3a6d-4f6e-9c1a-2d4e6f8a0b1c"

func build(t *testing.T, zone, id string) string {
	t.Helper()
	got, err := providerid.Build(zone, id)
	if err != nil {
		t.Fatalf("Build(%q, %q): %v", zone, id, err)
	}
	return got
}

func TestBuildWritesTheCCMLiteral(t *testing.T) {
	got := build(t, "fr-par-1", serverID)
	want := "scaleway://instance/fr-par-1/0b8c1b8e-3a6d-4f6e-9c1a-2d4e6f8a0b1c"
	if got != want {
		t.Fatalf("Build = %q, want %q", got, want)
	}
}

func TestParseInvertsBuildForEveryZone(t *testing.T) {
	ids := []string{
		serverID,
		"00000000-0000-0000-0000-000000000000",
		"ffffffff-ffff-ffff-ffff-ffffffffffff",
	}
	if len(scw.AllZones) == 0 {
		t.Fatal("the SDK lists no zones")
	}
	for _, zone := range scw.AllZones {
		for _, id := range ids {
			gotZone, gotID, err := providerid.Parse(build(t, string(zone), id))
			if err != nil {
				t.Fatalf("Parse(Build(%q, %q)): %v", zone, id, err)
			}
			if gotZone != string(zone) || gotID != id {
				t.Fatalf("Parse(Build(%q, %q)) = %q, %q", zone, id, gotZone, gotID)
			}
		}
	}
}

func TestZonesTheSDKDoesNotListYetRoundTrip(t *testing.T) {
	for _, zone := range []string{"fr-par-4", "nl-ams-9", "de-fra-1"} {
		if scw.Zone(zone).Exists() {
			t.Fatalf("%s is in scw.AllZones; pick a zone the SDK does not list", zone)
		}
		gotZone, gotID, err := providerid.Parse(build(t, zone, serverID))
		if err != nil || gotZone != zone || gotID != serverID {
			t.Fatalf("Parse(Build(%q)) = %q, %q, %v; a server in a newly opened zone must keep a usable providerID", zone, gotZone, gotID, err)
		}
	}
}

func TestBuildRefusesWhatParseRefuses(t *testing.T) {
	cases := []struct {
		name, zone, id string
	}{
		{name: "newline in zone", zone: "fr-par-1\n", id: serverID},
		{name: "slash in zone", zone: "fr-par-1/x", id: serverID},
		{name: "empty zone", zone: "", id: serverID},
		{name: "legacy alias", zone: "par1", id: serverID},
		{name: "zone digit zero", zone: "fr-par-0", id: serverID},
		{name: "cyrillic a in zone", zone: "fr-p\u0430r-1", id: serverID},
		{name: "empty id", zone: "fr-par-1", id: ""},
		{name: "upper-case id", zone: "fr-par-1", id: strings.ToUpper(serverID)},
		{name: "path in id", zone: "fr-par-1", id: serverID + "/action"},
		{name: "overlong id", zone: "fr-par-1", id: strings.Repeat("0", 1<<16)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := providerid.Build(tc.zone, tc.id)
			if !errors.Is(err, providerid.ErrInvalid) || got != "" {
				t.Fatalf("Build(%q, %q) = %q, %v; want ErrInvalid and no providerID", clip(tc.zone), clip(tc.id), clip(got), err)
			}
		})
	}
}

func TestParseRefusesEverythingElse(t *testing.T) {
	good := "scaleway://instance/fr-par-1/" + serverID
	cases := []struct {
		name string
		in   string
	}{
		{name: "empty", in: ""},
		{name: "aws form", in: "aws:///eu-west-1a/i-0abc"},
		{name: "kwok form", in: "kwok://fr-par-1/" + serverID},
		{name: "no instance part", in: "scaleway://fr-par-1/" + serverID},
		{name: "old ccm form with id only", in: "scaleway://" + serverID},
		{name: "baremetal type", in: "scaleway://baremetal/fr-par-1/" + serverID},
		{name: "upper-case type", in: "scaleway://INSTANCE/fr-par-1/" + serverID},
		{name: "upper-case scheme", in: "SCALEWAY://instance/fr-par-1/" + serverID},
		{name: "one slash after scheme", in: "scaleway:/instance/fr-par-1/" + serverID},
		{name: "three slashes after scheme", in: "scaleway:///instance/fr-par-1/" + serverID},
		{name: "empty zone", in: "scaleway://instance//" + serverID},
		{name: "empty id", in: "scaleway://instance/fr-par-1/"},
		{name: "zone only", in: "scaleway://instance/fr-par-1"},
		{name: "trailing slash", in: good + "/"},
		{name: "extra path part", in: good + "/extra"},
		{name: "action path smuggled after id", in: good + "/action"},
		{name: "extra part before zone", in: "scaleway://instance/x/fr-par-1/" + serverID},
		{name: "doubled slash before id", in: "scaleway://instance/fr-par-1//" + serverID},
		{name: "query", in: good + "?zone=nl-ams-1"},
		{name: "fragment", in: good + "#x"},
		{name: "leading space", in: " " + good},
		{name: "trailing space", in: good + " "},
		{name: "trailing newline", in: good + "\n"},
		{name: "embedded newline", in: "scaleway://instance/fr-par-1\n/" + serverID},
		{name: "nul byte", in: good + "\x00"},
		{name: "upper-case zone", in: "scaleway://instance/FR-PAR-1/" + serverID},
		{name: "zone digit zero", in: "scaleway://instance/fr-par-0/" + serverID},
		{name: "two-digit zone", in: "scaleway://instance/fr-par-10/" + serverID},
		{name: "four-letter city", in: "scaleway://instance/fr-pari-1/" + serverID},
		{name: "two-letter city", in: "scaleway://instance/fr-pa-1/" + serverID},
		{name: "three-letter country", in: "scaleway://instance/fra-par-1/" + serverID},
		{name: "digit in city", in: "scaleway://instance/fr-p4r-1/" + serverID},
		{name: "legacy zone alias", in: "scaleway://instance/par1/" + serverID},
		{name: "region instead of zone", in: "scaleway://instance/fr-par/" + serverID},
		{name: "dot-dot zone", in: "scaleway://instance/../" + serverID},
		{name: "percent-encoded zone", in: "scaleway://instance/fr%2Dpar%2D1/" + serverID},
		{name: "non-uuid id", in: "scaleway://instance/fr-par-1/i-0abc"},
		{name: "uuid without dashes", in: "scaleway://instance/fr-par-1/0b8c1b8e3a6d4f6e9c1a2d4e6f8a0b1c"},
		{name: "upper-case uuid", in: "scaleway://instance/fr-par-1/" + strings.ToUpper(serverID)},
		{name: "uuid in braces", in: "scaleway://instance/fr-par-1/{" + serverID + "}"},
		{name: "short uuid", in: "scaleway://instance/fr-par-1/" + serverID[:35]},
		{name: "long uuid", in: "scaleway://instance/fr-par-1/" + serverID + "0"},
		{name: "path traversal in id", in: "scaleway://instance/fr-par-1/../security_groups/" + serverID},
		{name: "cyrillic a in zone", in: "scaleway://instance/fr-p\u0430r-1/" + serverID},
		{name: "fullwidth digit in zone", in: "scaleway://instance/fr-par-\uff11/" + serverID},
		{name: "zero-width space in id", in: "scaleway://instance/fr-par-1/" + serverID[:8] + "\u200b" + serverID[8:]},
		{name: "right-to-left override", in: "scaleway://instance/fr-par-1/\u202e" + serverID},
		{name: "invalid utf-8", in: "scaleway://instance/fr-par-1/" + serverID + "\xff"},
		{name: "overlong zone", in: "scaleway://instance/" + strings.Repeat("a", 4096) + "/" + serverID},
		{name: "overlong id", in: "scaleway://instance/fr-par-1/" + strings.Repeat("0", 1<<16)},
		{name: "overlong repeated literal", in: strings.Repeat(good, 1000)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			zone, id, err := providerid.Parse(tc.in)
			if !errors.Is(err, providerid.ErrInvalid) {
				t.Fatalf("Parse(%q) error = %v, want ErrInvalid", clip(tc.in), err)
			}
			if zone != "" || id != "" {
				t.Fatalf("Parse(%q) = %q, %q with an error, want both empty", clip(tc.in), zone, id)
			}
		})
	}
}

func TestParseErrorQuotesAShortInput(t *testing.T) {
	_, _, err := providerid.Parse("aws:///eu-west-1a/i-0abc")
	if err == nil || !strings.Contains(err.Error(), `"aws:///eu-west-1a/i-0abc"`) {
		t.Fatalf("Parse error = %v, want it to quote the input", err)
	}
}

func TestParseErrorTextIsBoundedAndPrintable(t *testing.T) {
	hostile := []string{
		"scaleway://instance/fr-par-1/" + strings.Repeat("0", 1<<16),
		"scaleway://instance/fr-par-1\n/" + serverID,
		"scaleway://instance/fr-par-1/\u202e\x1b[2J" + serverID,
		strings.Repeat("\x00", 300),
	}
	for _, in := range hostile {
		_, _, err := providerid.Parse(in)
		if err == nil {
			t.Fatalf("Parse(%q) accepted hostile input", clip(in))
		}
		text := err.Error()
		if len(text) > 200 {
			t.Errorf("Parse(%q) error is %d bytes, want at most 200", clip(in), len(text))
		}
		for _, r := range text {
			if r > unicode.MaxASCII || !unicode.IsPrint(r) {
				t.Errorf("Parse(%q) error holds byte %U: %q", clip(in), r, clip(text))
				break
			}
		}
	}
}

func clip(s string) string {
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}
