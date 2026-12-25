//go:build windows

package harness

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInstalledProductUsesExactNativeIdentity(t *testing.T) {
	root := filepath.Join(t.TempDir(), "native, application [local]")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "Product.exe")
	if err := os.WriteFile(path, []byte("native executable"), 0600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "Other.exe")
	if err := os.WriteFile(other, []byte("different executable"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, display, location, icon, want string }{
		{"location", "Product 12.1", root, "", path},
		{"quoted icon", "Product 12.1", "", `"` + path + `",0`, path},
		{"unquoted icon", "Product", "", path + `,0`, path},
		{"icon without index", "Product", "", path, path},
		{"user install", "Product (User)", root, "", path},
		{"versioned user install", "Product 12.1 (User)", "", `"` + path + `",0`, path},
		{"different product", "OtherProduct 12.1", root, path, ""},
		{"companion product", "Product Companion 12.1", root, path, ""},
		{"companion user install", "Product Companion (User)", root, path, ""},
		{"different executable", "Product (User)", "", other + `,0`, ""},
		{"missing executable", "Product 12.1", filepath.Join(root, "absent"), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nativeInstalledProductExecutable("Product", "Product.exe", tc.display, tc.location, tc.icon); got != tc.want {
				t.Fatalf("installed identity %q, want %q", got, tc.want)
			}
		})
	}
}
