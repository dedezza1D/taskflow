package main

import "testing"

func TestDesktopModelMustBeOnLoopback(t *testing.T) {
	for endpoint, allowed := range map[string]bool{
		"http://127.0.0.1:11434":    true,
		"http://[::1]:11434":        true,
		"http://localhost:11434":    false,
		"http://192.168.0.10:11434": false,
		"https://api.example.com":   false,
	} {
		if err := requireLoopbackURL(endpoint); (err == nil) != allowed {
			t.Errorf("%s: err = %v, allowed = %v", endpoint, err, allowed)
		}
	}
}
