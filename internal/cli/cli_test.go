package cli

import "testing"

func TestValidateListenAddr(t *testing.T) {
	cases := []struct {
		addr  string
		token bool
		ok    bool
	}{
		{"127.0.0.1:7331", false, true},
		{"localhost:7331", false, true},
		{"[::1]:7331", false, true},
		{"0.0.0.0:7331", false, false},
		{":7331", false, false},
		{"192.168.1.10:7331", false, false},
		{"0.0.0.0:7331", true, true},
		{"192.168.1.10:7331", true, true},
		{"not-a-host-port", false, false},
	}
	for _, c := range cases {
		err := validateListenAddr(c.addr, c.token)
		if (err == nil) != c.ok {
			t.Fatalf("validateListenAddr(%q, token=%v) err=%v want ok=%v", c.addr, c.token, err, c.ok)
		}
	}
}
