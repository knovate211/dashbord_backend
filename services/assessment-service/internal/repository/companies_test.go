package repository

import (
	"errors"
	"strings"
	"testing"
)

func TestCompanySlug(t *testing.T) {
	for name, want := range map[string]string{
		"Acme":                 "acme",
		"Acme & Sons Pvt. Ltd": "acme-sons-pvt-ltd",
		"  --Knovete 2.0!  ":   "knovete-2-0",
		"नॉवेट":                "company",
		"!!!":                  "company",
	} {
		if got := companySlug(name); got != want {
			t.Errorf("companySlug(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestNextSlug(t *testing.T) {
	if got := nextSlug("acme", nil); got != "acme" {
		t.Errorf("free slug = %q", got)
	}
	if got := nextSlug("acme", map[string]bool{"acme": true, "acme-2": true, "acme-corp": true}); got != "acme-3" {
		t.Errorf("clashing slug = %q, want acme-3", got)
	}
}

func TestCleanCompanyFields(t *testing.T) {
	if got, err := cleanCompanyName("  Acme "); err != nil || got != "Acme" {
		t.Errorf("trimmed name = %q, %v", got, err)
	}
	// The limit counts characters, not bytes.
	if _, err := cleanCompanyName(strings.Repeat("न", maxCompanyName)); err != nil {
		t.Errorf("name at the limit refused: %v", err)
	}
	for _, bad := range []string{"", "   ", strings.Repeat("a", maxCompanyName+1)} {
		if _, err := cleanCompanyName(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("name of %d bytes: err = %v, want ErrInvalid", len(bad), err)
		}
	}
	for _, ok := range []string{"", "https://acme.com", "http://acme.com/a?b=c"} {
		if _, err := cleanURL("website", ok); err != nil {
			t.Errorf("cleanURL(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"acme.com", "javascript:alert(1)", "https://", "ftp://acme.com"} {
		if _, err := cleanURL("website", bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("cleanURL(%q) = %v, want ErrInvalid", bad, err)
		}
	}
}
