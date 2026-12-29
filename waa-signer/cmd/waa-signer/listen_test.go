package main

import "testing"

func TestValidateListenAddress(t *testing.T) {
	for _, tc := range []struct {
		addr, secret string
		wantError    bool
	}{
		{"127.0.0.1:8081", "", false},
		{"[::1]:8081", "", false},
		{"localhost:8081", "", false},
		{"0.0.0.0:10000", "", true},
		{":8081", "", true},
		{"[::]:8081", "", true},
		{"192.168.1.2:8081", "", true},
		{"0.0.0.0:10000", "  ", true},
		{"0.0.0.0:10000", "secret-from-flag", false},
		{"invalid", "secret", true},
	} {
		t.Run(tc.addr+"/"+tc.secret, func(t *testing.T) {
			err := validateListenAddress(tc.addr, tc.secret)
			if (err != nil) != tc.wantError {
				t.Fatalf("validateListenAddress(%q): %v", tc.addr, err)
			}
		})
	}
}
