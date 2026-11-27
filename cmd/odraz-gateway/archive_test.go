package main

import "testing"

func TestBackendIDCannotStartWithAt(t *testing.T) {
	if _, err := parseBackend("id=@archive-target,vendor=nextcloud,url=https://h"); err == nil {
		t.Error("an id starting with @ is the gateway's own")
	}
}
