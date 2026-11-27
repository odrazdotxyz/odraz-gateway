package main

import "testing"

func TestBackendIDCannotStartWithAt(t *testing.T) {
	if _, err := parseBackend("id=@archive-target,vendor=nextcloud,url=https://h"); err == nil {
		t.Error("an id starting with @ is the gateway's own")
	}
}

func TestBackendCanonicalURL(t *testing.T) {
	be, err := parseBackend("vendor=nextcloud,url=http://nextcloud,canonical-url=https://cloud.example.org/")
	if err != nil || be.CanonicalURL != "https://cloud.example.org" {
		t.Errorf("%+v %v", be, err)
	}
	if _, err := parseBackend("vendor=nextcloud,url=http://nextcloud,canonical-url=cloud.example.org"); err == nil {
		t.Error("a canonical url needs a scheme")
	}
}
