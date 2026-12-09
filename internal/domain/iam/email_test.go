package iam

import (
	"strings"
	"testing"
)

func TestValidateEmail(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"albie@example.com", "a.b+c@mail.example.co.za", "x@y.io", strings.Repeat("a", 64) + "@example.com"} {
		if err := ValidateEmail(ok); err != nil {
			t.Errorf("ValidateEmail(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "no-at.example.com", "two@@example.com", "a@b@example.com", "@example.com", "a@", "a@localhost",
		"a @example.com", "a@exa mple.com", "a@example.com\r\nBcc: x@y.z", "a@example.com\n", "\"a\"@example.com",
		"a,b@example.com", "a;b@example.com", "<a>@example.com", "a@[127.0.0.1]", "a@-x.com", "a@x-.com", "a@x..com",
		"é@example.com", strings.Repeat("a", 65) + "@example.com", "a@" + strings.Repeat("b", 250) + ".com",
	} {
		if err := ValidateEmail(bad); err == nil {
			t.Errorf("ValidateEmail(%q) = nil, want an error", bad)
		}
	}
	if !SameEmail("Albie@Example.com", "albie@example.COM") || SameEmail("", "") || SameEmail("a@b.c", "a@b.d") {
		t.Error("SameEmail")
	}
}

// FuzzValidateEmail: an address that is taken never holds a character that
// could end a header or start another.
func FuzzValidateEmail(f *testing.F) {
	for _, seed := range []string{"a@b.co", "a@b.co\r\nX: y", "a\x00@b.co", "a@b.co\u2028"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, address string) {
		if ValidateEmail(address) != nil {
			return
		}
		if strings.ContainsAny(address, "\r\n\x00 <>,;:\"") || strings.Count(address, "@") != 1 || len(address) > MaxEmailLength {
			t.Fatalf("ValidateEmail took %q", address)
		}
		for _, r := range address {
			if r < 0x21 || r > 0x7e {
				t.Fatalf("ValidateEmail took %q, with %U", address, r)
			}
		}
	})
}
