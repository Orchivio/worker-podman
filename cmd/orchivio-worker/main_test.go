package main

import "testing"

func TestParseRoutesEnv(t *testing.T) {
	routes, err := parseRoutes(`[{"name":"nexus","url":"https://n.example/","auth":{"type":"basic","username":"u","secret":"s"}}]`)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || routes[0].Name != "nexus" || routes[0].Auth.Username != "u" || routes[0].Auth.Secret != "s" {
		t.Fatalf("routes = %+v", routes)
	}
}

func TestParseRoutesEmptyAndBroken(t *testing.T) {
	if r, err := parseRoutes(""); err != nil || r != nil {
		t.Fatalf("empty: %v %v", r, err)
	}
	if _, err := parseRoutes("{nope"); err == nil {
		t.Fatal("want error")
	}
}
