package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Some stations put a vendor resolver on loopback. For this plugin's
// SoundCloud hosts use the DNS supplied by Wi-Fi DHCP, when available.
func cloudTransport() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	conf, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return tr
	}
	loopback := false
	for _, line := range strings.Split(string(conf), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if !net.ParseIP(fields[1]).IsLoopback() {
				return tr
			}
			loopback = true
		}
	}
	if !loopback {
		return tr
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	lease, err := exec.CommandContext(ctx, "dhcpcd", "-U", "wlan0").Output()
	if err != nil {
		return tr
	}
	for _, line := range strings.Split(string(lease), "\n") {
		value, ok := strings.CutPrefix(line, "domain_name_servers=")
		if !ok {
			continue
		}
		for _, s := range strings.Fields(strings.Trim(value, "'\"")) {
			ip := net.ParseIP(s)
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			address := net.JoinHostPort(ip.String(), "53")
			dial := net.Dialer{Timeout: 4 * time.Second, Resolver: &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, address)
			}}}
			fallback := tr.DialContext
			tr.DialContext = func(ctx context.Context, network, host string) (net.Conn, error) {
				conn, err := dial.DialContext(ctx, network, host)
				if err != nil && ctx.Err() == nil {
					return fallback(ctx, network, host)
				}
				return conn, err
			}
			return tr
		}
	}
	return tr
}
