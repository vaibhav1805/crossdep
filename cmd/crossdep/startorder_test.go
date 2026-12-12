package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A compose depends_on with nothing else naming the target only orders
// startup (issue 6): it is kept, flagged start-order and hidden unless
// --start-order is given.
func TestStartOrderHiddenByDefault(t *testing.T) {
	root := t.TempDir()
	compose := `services:
  web:
    build: ./web
    depends_on: [cart, quote]
    environment:
      CART_ADDR: cart:7070
  cart:
    build: ./cart
  quote:
    build: ./quote
`
	if err := os.WriteFile(filepath.Join(root, "compose.yaml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	db := scanPaths(t, root)

	if got := keys(depNodes(t, db, "deps", "web")); len(got) != 1 || got[0] != "cart" {
		t.Errorf("deps web = %v, want [cart]", got)
	}
	got := depNodes(t, db, "deps", "web", "--start-order")
	if len(got) != 2 || !has(got["quote"], "start-order") {
		t.Errorf("deps web --start-order = %v, want cart and quote flagged start-order", got)
	}
}
