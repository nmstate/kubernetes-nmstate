/*
Copyright The Kubernetes NMState Authors.


Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package probe

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMissingNetworkConfiguration(t *testing.T) {
	dir := t.TempDir()
	const show = `#!/bin/sh
printf '%s\n' '{"routes":{"running":[]},"dns-resolver":{"running":{"server":[]}}}'
`
	// The stub must be executable by the test user.
	if err := os.WriteFile(filepath.Join(dir, "nmstatectl"), []byte(show), 0o700); err != nil { // #nosec G306
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	// Bound selection so a regression fails without waiting for both probe timeouts.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	probes := Select(ctx, nil)
	if ctx.Err() != nil {
		t.Fatal("selection waited for missing network configuration")
	}
	if len(probes) != 2 || probes[0].name != "api-server" || probes[1].name != "node-readiness" {
		t.Fatalf("expected only the internal probes, got %v", probes)
	}
}

func TestProbeRequirements(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     string
		ping, dns bool
	}{
		{name: "missing fields", state: "{}"},
		{name: "static DNS only", state: "dns-resolver: {config: {server: [192.0.2.1]}}"},
		{name: "running DNS only", state: "dns-resolver: {running: {server: [192.0.2.1]}}", dns: true},
		{name: "default gateway only", state: `routes:
  running:
  - destination: 0.0.0.0/0
    next-hop-address: 192.0.2.1
    next-hop-interface: eth0
    table-id: 254`, ping: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, err := yamlToGJson(tc.state)
			if err != nil {
				t.Fatal(err)
			}
			if ping, dns := pingRequirements(state), dnsRequirements(state); ping != tc.ping || dns != tc.dns {
				t.Fatalf("got ping=%t dns=%t, want ping=%t dns=%t", ping, dns, tc.ping, tc.dns)
			}
		})
	}
}

// nolint: funlen
func TestDefaultGatewayParsing(t *testing.T) {
	tests := []struct {
		desc          string
		status        string
		expectedGw    string
		expectedIface string
		shouldErr     bool
	}{
		{
			desc: "one single gateway",
			status: `routes:
  running:
  - destination: 172.30.0.0/16
    next-hop-interface: eth0
    next-hop-address: 169.254.169.4
    table-id: 254
  - destination: 0.0.0.0/0
    next-hop-interface: eth1
    next-hop-address: 10.46.55.254
    metric: 48
    table-id: 254
`,
			expectedGw:    "10.46.55.254",
			expectedIface: "eth1",
		}, {
			desc: "two gateways, one on custom routing table",
			status: `routes:
  running:
  - destination: 172.30.0.0/16
    next-hop-interface: eth0
    next-hop-address: 169.254.169.4
    table-id: 254
  - destination: 0.0.0.0/0
    next-hop-interface: eth0
    next-hop-address: 169.254.169.4
    table-id: 56
  - destination: 0.0.0.0/0
    next-hop-interface: eth1
    next-hop-address: 10.46.55.254
    metric: 48
    table-id: 254
`,
			expectedGw:    "10.46.55.254",
			expectedIface: "eth1",
		}, {
			desc: "no next-hop-address",
			status: `routes:
  running:
  - destination: 172.30.0.0/16
    next-hop-interface: eth0
    next-hop-address: 169.254.169.4
    table-id: 254
`,
			shouldErr: true,
		}, {
			desc: "one single IPv6 gateway",
			status: `routes:
  running:
  - destination: ::/0
    next-hop-interface: eth0
    next-hop-address: fe80::dead:beef:fe51:782d
    table-id: 254
`,
			expectedGw:    "fe80::dead:beef:fe51:782d",
			expectedIface: "eth0",
		}, {
			desc: "two IPv6 gateways, one on custom routing table",
			status: `routes:
  running:
  - destination: ::/0
    next-hop-interface: eth0
    next-hop-address: fe80::dead:beef:fe51:782d
    table-id: 254
  - destination: ::/0
    next-hop-interface: eth1
    next-hop-address: fe80::baad:cafe:fe51:782d
    table-id: 56
`,
			expectedGw:    "fe80::dead:beef:fe51:782d",
			expectedIface: "eth0",
		}, {
			desc: "dual-stack with single gateway per IP stack",
			status: `routes:
  running:
  - destination: 0.0.0.0/0
    next-hop-interface: eth0
    next-hop-address: 10.46.55.254
    table-id: 254
  - destination: ::/0
    next-hop-interface: eth0
    next-hop-address: fe80::dead:beef:fe51:782d
    table-id: 254
`,
			expectedGw:    "10.46.55.254",
			expectedIface: "eth0",
		}, {
			desc: "dual-stack with missing IPv4 default gateway",
			status: `routes:
  running:
  - destination: 172.30.0.0/16
    next-hop-interface: eth0
    next-hop-address: 169.254.169.4
    table-id: 254
  - destination: ::/0
    next-hop-interface: eth1
    next-hop-address: fe80::dead:beef:fe51:782d
    table-id: 254
`,
			expectedGw:    "fe80::dead:beef:fe51:782d",
			expectedIface: "eth1",
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			gJSON, err := yamlToGJson(test.status)
			if err != nil {
				t.Fatalf("failed to parse test status, %v", err)
			}
			defaultGw, err := defaultGw(gJSON)
			if err != nil && !test.shouldErr {
				t.Fatalf("unexpected error %v", err)
			}
			if test.shouldErr && err == nil {
				t.Fatalf("expecting error, did not fail")
			}

			expectedRoute := Route{
				nextHop: net.ParseIP(test.expectedGw),
				iface:   test.expectedIface,
			}

			if !expectedRoute.nextHop.Equal(defaultGw.nextHop) || expectedRoute.iface != defaultGw.iface {
				t.Fatalf("expecting %+v, got %+v", expectedRoute, defaultGw)
			}
		})
	}
}
