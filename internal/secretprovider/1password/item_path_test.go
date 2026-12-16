package onepassword

import (
	"errors"
	"testing"
)

func TestParseOPItemPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		path      string
		expected  OPItemPath
		expectErr bool
	}{
		{name: "vault and item", path: "op://Doco-CD/Secret Test", expected: OPItemPath{Vault: "Doco-CD", Item: "Secret Test"}},
		{name: "uppercase scheme", path: "OP://Doco-CD/Secret Test", expected: OPItemPath{Vault: "Doco-CD", Item: "Secret Test"}},
		{name: "mixed-case scheme", path: "Op://Doco-CD/Secret Test/Production", expected: OPItemPath{Vault: "Doco-CD", Item: "Secret Test", Section: "Production"}},
		{name: "trailing slash is ignored", path: "op://Doco-CD/Secret Test/", expected: OPItemPath{Vault: "Doco-CD", Item: "Secret Test"}},
		{name: "with section", path: "op://Doco-CD/Secret Test/Production", expected: OPItemPath{Vault: "Doco-CD", Item: "Secret Test", Section: "Production"}},
		{name: "url encoded segments", path: "op://My%20Vault/My%2FItem/Prod%20Env", expected: OPItemPath{Vault: "My Vault", Item: "My/Item", Section: "Prod Env"}},
		{name: "url encoded question mark", path: "op://My%20Vault/What%3F", expected: OPItemPath{Vault: "My Vault", Item: "What?"}},
		{name: "vault name with spaces", path: "op://My Vault/item", expected: OPItemPath{Vault: "My Vault", Item: "item"}},
		{name: "missing prefix", path: "Doco-CD/Secret Test", expectErr: true},
		{name: "vault only", path: "op://Doco-CD", expectErr: true},
		{name: "too many segments", path: "op://Doco-CD/Secret Test/Section/field", expectErr: true},
		{name: "empty vault", path: "op:///item", expectErr: true},
		{name: "whitespace item", path: "op://vault/%20", expectErr: true},
		{name: "empty section", path: "op://vault/item//", expectErr: true},
		{name: "query not supported", path: "op://vault/item?attribute=otp", expectErr: true},
		{name: "invalid escape", path: "op://vault/item%zz", expectErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseOPItemPath(tc.path)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}

				if !errors.Is(err, errInvalidItemPath) {
					t.Fatalf("expected errInvalidItemPath, got %v", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if *got != tc.expected {
				t.Fatalf("expected %+v, got %+v", tc.expected, *got)
			}
		})
	}
}
