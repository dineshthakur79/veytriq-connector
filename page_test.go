package main

import (
	"strings"
	"testing"
)

func TestPageListensOnlyOnThisMachineOrItsPrivateNetwork(t *testing.T) {
	t.Setenv("VEYTRIQ_PAGE_LISTEN", "8.8.8.8:47600")
	if _, err := serve(47600); err == nil || !strings.Contains(err.Error(), "not an address of this machine") {
		t.Fatalf("the page was opened on a public address: %v", err)
	}
	t.Setenv("VEYTRIQ_PAGE_LISTEN", "127.0.0.1:0")
	if address, err := serve(47600); err != nil || address != "http://127.0.0.1:47600/" {
		t.Fatalf("the page was not opened where asked: %v %s", err, address)
	}
}
