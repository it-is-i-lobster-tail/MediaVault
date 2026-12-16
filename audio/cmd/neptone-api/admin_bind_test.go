package main

import (
	"net"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
)

func TestAdminBind(t *testing.T) {
	for _, tt := range []struct{ ip, port, want string }{
		{"10.2.3.4", "8446", "10.2.3.4:8446"},
		{"fd00::42", "8446", "[fd00::42]:8446"},
		{"", "8446", ""}, {"0.0.0.0", "8446", ""}, {"::", "8446", ""},
		{"203.0.113.1", "8446", ""}, {"api", "8446", ""},
		{"10.2.3.4", "", ""}, {"10.2.3.4", "0", ""}, {"10.2.3.4", "65536", ""},
		{"10.2.3.4", "8443", ""}, {"10.2.3.4", "8444", ""},
	} {
		t.Setenv("NEPTONE_ADMIN_BIND_IP", tt.ip)
		t.Setenv("NEPTONE_ADMIN_BIND_PORT", tt.port)
		c := core.Config{Listen: "10.2.3.4:8443", Enrollment: &core.EnrollmentConfig{Listen: "10.2.3.4:8444"}}
		if err := configureAdminBind(&c); (err == nil) != (tt.want != "") || string(c.AdminListen) != tt.want {
			t.Fatalf("%s:%s got %q, %v", tt.ip, tt.port, c.AdminListen, err)
		}
	}
}

func TestPrivateBridgeIP(t *testing.T) {
	var addrs []net.Addr
	for i, s := range []string{"127.0.0.1", "203.0.113.5", "172.19.0.3", "192.168.1.1"} {
		addrs = append(addrs, &net.IPNet{IP: net.ParseIP(s)})
		got, err := privateBridgeIP(addrs)
		if (err == nil) != (i == 2) || (err == nil && got != "172.19.0.3") {
			t.Fatalf("addresses %v yielded %s, %v", addrs, got, err)
		}
	}
}
