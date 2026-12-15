package main

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"strconv"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
)

// A Pod gets its primary IP from the downward API. A Compose container
// on one bridge can discover its own private IPv4 address. Never fall
// back to a wildcard or the shared listener if discovery fails.
func configureAdminBind(c *core.Config) error {
	port := os.Getenv("NEPTONE_ADMIN_BIND_PORT")
	host, explicit := os.LookupEnv("NEPTONE_ADMIN_BIND_IP")
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || c.AdminListen != "" {
		return errors.New("NEPTONE_ADMIN_BIND_PORT requires a valid port and no admin_listen setting")
	}
	if !explicit {
		addrs, err := net.InterfaceAddrs()
		if err != nil {
			return err
		}
		host, err = privateBridgeIP(addrs)
		if err != nil {
			return err
		}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsPrivate() || ip.Zone() != "" {
		return errors.New("NEPTONE_ADMIN_BIND_IP requires a private IP")
	}
	addr := netip.AddrPortFrom(ip, uint16(n)).String()
	if addr == c.Listen || (c.Enrollment != nil && (addr == c.Enrollment.Listen || addr == c.Enrollment.APIAddress || addr == c.Enrollment.EnrollAddress)) {
		return errors.New("admin binding conflicts with a public or enrollment address")
	}
	c.AdminListen = core.AdminAddress(addr)
	return nil
}

func privateBridgeIP(addrs []net.Addr) (string, error) {
	var host string
	for _, addr := range addrs {
		ip, ok := addr.(*net.IPNet)
		if !ok || ip.IP.To4() == nil || !ip.IP.IsPrivate() {
			continue
		}
		if host != "" {
			return "", errors.New("multiple private IPv4 addresses: set NEPTONE_ADMIN_BIND_IP")
		}
		host = ip.IP.String()
	}
	if host == "" {
		return "", errors.New("no private IPv4 address for administration")
	}
	return host, nil
}
