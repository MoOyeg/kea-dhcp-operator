/*
Copyright 2024.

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

package kea

import (
	"encoding/json"
	"testing"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
)

var _ = keav1alpha1.KeaDhcp4ServerSpec{
	DDNSSendUpdates:           nil,
	DDNSOverrideNoUpdate:      nil,
	DDNSOverrideClientUpdate:  nil,
	DDNSReplaceClientName:     "",
	DDNSGeneratedPrefix:       "",
	DDNSQualifyingSuffix:      "",
	DDNSUseConflictResolution: nil,
}

func TestDhcp4MinimalConfig(t *testing.T) {
	spec := &keav1alpha1.KeaDhcp4ServerSpec{
		InterfacesConfig: keav1alpha1.InterfacesConfig{
			Interfaces: []string{testInterfaceEth0},
		},
	}
	renderer := NewDhcp4ConfigRenderer(spec)
	data, err := renderer.RenderJSON()
	if err != nil {
		t.Fatalf("RenderJSON failed: %v", err)
	}

	// Verify valid JSON
	var root map[string]interface{}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	// Must have "Dhcp4" root key
	dhcp4, ok := root["Dhcp4"].(map[string]interface{})
	if !ok {
		t.Fatal("expected 'Dhcp4' root key in JSON output")
	}

	// Must have interfaces-config
	ic, ok := dhcp4["interfaces-config"].(map[string]interface{})
	if !ok {
		t.Fatal("expected 'interfaces-config' in Dhcp4")
	}
	ifaces, ok := ic["interfaces"].([]interface{})
	if !ok {
		t.Fatal("expected 'interfaces' to be an array")
	}
	if len(ifaces) != 1 || ifaces[0] != testInterfaceEth0 {
		t.Fatalf("expected interfaces ['eth0'], got %v", ifaces)
	}

	// Should not have optional sections
	for _, key := range []string{"subnet4", "shared-networks", testLeaseDatabaseK, testHooksLibrariesK} {
		if _, ok := dhcp4[key]; ok {
			t.Fatalf("expected key %q not to be set in minimal config", key)
		}
	}
}

func TestDhcp4FullConfig(t *testing.T) {
	validLifetime := int32(4000)
	renewTimer := int32(1000)
	rebindTimer := int32(2000)
	authoritative := true
	redetect := false
	spec := &keav1alpha1.KeaDhcp4ServerSpec{
		InterfacesConfig: keav1alpha1.InterfacesConfig{
			Interfaces:     []string{testInterfaceEth0, "eth1"},
			DHCPSocketType: "raw",
			ReDetect:       &redetect,
		},
		ValidLifetime: &validLifetime,
		RenewTimer:    &renewTimer,
		RebindTimer:   &rebindTimer,
		Authoritative: &authoritative,
		ServerTag:     testServerName1,
		LeaseDatabase: &keav1alpha1.DatabaseConfig{
			Type: keav1alpha1.DatabaseTypeMemfile,
		},
		Subnet4: []keav1alpha1.Subnet4{
			{
				ID:     1,
				Subnet: testSubnet4,
				Pools: []keav1alpha1.Pool4{
					{Pool: "192.168.1.10 - 192.168.1.200"},
				},
			},
		},
		OptionData: []keav1alpha1.OptionData{
			{Name: "routers", Data: "192.168.1.1"},
		},
		Loggers: []keav1alpha1.LoggerConfig{
			{Name: testNameDhcp4, Severity: testSeverityInfo},
		},
		ControlSocket: &keav1alpha1.ControlSocket{
			SocketType: testSocketTypeUnix,
			SocketName: testCtrlSocketPath,
		},
	}

	renderer := NewDhcp4ConfigRenderer(spec)
	data, err := renderer.RenderJSON()
	if err != nil {
		t.Fatalf("RenderJSON failed: %v", err)
	}

	var root map[string]interface{}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	dhcp4, ok := root["Dhcp4"].(map[string]interface{})
	if !ok {
		t.Fatal("expected 'Dhcp4' root key")
	}

	// Verify all expected sections are present
	for _, key := range []string{
		"interfaces-config", "valid-lifetime", "renew-timer", "rebind-timer",
		"authoritative", "server-tag", testLeaseDatabaseK, "subnet4",
		"option-data", "loggers", testControlSocketsK,
	} {
		if _, ok := dhcp4[key]; !ok {
			t.Errorf("expected key %q to be present in full config", key)
		}
	}

	// Check valid-lifetime
	if vl, ok := dhcp4["valid-lifetime"].(float64); !ok || int32(vl) != 4000 {
		t.Errorf("expected valid-lifetime 4000, got %v", dhcp4["valid-lifetime"])
	}

	// Check server-tag
	if dhcp4["server-tag"] != testServerName1 {
		t.Errorf("expected server-tag 'server1', got %v", dhcp4["server-tag"])
	}

	// Check authoritative
	if dhcp4["authoritative"] != true {
		t.Errorf("expected authoritative true, got %v", dhcp4["authoritative"])
	}
}

func TestDhcp4WithDhcpDdnsConnectivity(t *testing.T) {
	enabled := true
	port := int32(53002)
	senderPort := int32(0)
	queueSize := int32(2048)
	spec := &keav1alpha1.KeaDhcp4ServerSpec{
		InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{testInterfaceEth0}},
		DhcpDdns: &keav1alpha1.DhcpDdnsConfig{
			EnableUpdates: &enabled,
			ServerIP:      "192.0.2.10",
			ServerPort:    &port,
			SenderPort:    &senderPort,
			MaxQueueSize:  &queueSize,
			NCRProtocol:   testNCRProtocolUDP,
			NCRFormat:     testNCRFormatJSON,
		},
	}

	data, err := NewDhcp4ConfigRenderer(spec).RenderJSON()
	if err != nil {
		t.Fatalf("RenderJSON failed: %v", err)
	}

	var root map[string]interface{}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	ddns := root["Dhcp4"].(map[string]interface{})["dhcp-ddns"].(map[string]interface{})
	if ddns["enable-updates"] != true || ddns["server-ip"] != "192.0.2.10" {
		t.Errorf("unexpected dhcp-ddns connectivity: %v", ddns)
	}
	if int32(ddns["server-port"].(float64)) != port ||
		int32(ddns["sender-port"].(float64)) != senderPort ||
		int32(ddns["max-queue-size"].(float64)) != queueSize {
		t.Errorf("unexpected dhcp-ddns ports or queue size: %v", ddns)
	}
	if ddns["ncr-protocol"] != testNCRProtocolUDP || ddns["ncr-format"] != testNCRFormatJSON {
		t.Errorf("unexpected dhcp-ddns encoding: %v", ddns)
	}
}

func TestDhcp4SubnetsAndPools(t *testing.T) {
	code := int32(3)
	spec := &keav1alpha1.KeaDhcp4ServerSpec{
		InterfacesConfig: keav1alpha1.InterfacesConfig{
			Interfaces: []string{"*"},
		},
		Subnet4: []keav1alpha1.Subnet4{
			{
				ID:     1,
				Subnet: testSubnet4,
				Pools: []keav1alpha1.Pool4{
					{Pool: "192.168.1.10 - 192.168.1.100"},
					{Pool: "192.168.1.150 - 192.168.1.200"},
				},
				OptionData: []keav1alpha1.OptionData{
					{Name: "routers", Data: "192.168.1.1"},
				},
				Reservations: []keav1alpha1.Reservation{
					{
						HWAddress: "aa:bb:cc:dd:ee:01",
						IPAddress: "192.168.1.50",
						Hostname:  "reserved-host",
					},
				},
			},
			{
				ID:     2,
				Subnet: "10.0.0.0/8",
				Pools: []keav1alpha1.Pool4{
					{Pool: "10.0.0.10 - 10.0.0.200"},
				},
				OptionData: []keav1alpha1.OptionData{
					{Code: &code, Data: "10.0.0.1"},
				},
			},
		},
	}

	renderer := NewDhcp4ConfigRenderer(spec)
	data, err := renderer.RenderJSON()
	if err != nil {
		t.Fatalf("RenderJSON failed: %v", err)
	}

	var root map[string]interface{}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	dhcp4 := root["Dhcp4"].(map[string]interface{})
	subnets, ok := dhcp4["subnet4"].([]interface{})
	if !ok {
		t.Fatal("expected subnet4 to be an array")
	}
	if len(subnets) != 2 {
		t.Fatalf("expected 2 subnets, got %d", len(subnets))
	}

	// Check first subnet
	sub1 := subnets[0].(map[string]interface{})
	if int32(sub1["id"].(float64)) != 1 {
		t.Errorf("expected subnet 1 id=1, got %v", sub1["id"])
	}
	if sub1["subnet"] != testSubnet4 {
		t.Errorf("expected subnet '192.168.1.0/24', got %v", sub1["subnet"])
	}
	pools := sub1["pools"].([]interface{})
	if len(pools) != 2 {
		t.Fatalf("expected 2 pools in subnet 1, got %d", len(pools))
	}

	// Check reservations in first subnet
	reservations, ok := sub1["reservations"].([]interface{})
	if !ok {
		t.Fatal("expected reservations in subnet 1")
	}
	if len(reservations) != 1 {
		t.Fatalf("expected 1 reservation, got %d", len(reservations))
	}
	res1 := reservations[0].(map[string]interface{})
	if res1["hw-address"] != "aa:bb:cc:dd:ee:01" {
		t.Errorf("expected hw-address 'aa:bb:cc:dd:ee:01', got %v", res1["hw-address"])
	}

	// Check second subnet has option with code
	sub2 := subnets[1].(map[string]interface{})
	opts := sub2["option-data"].([]interface{})
	opt := opts[0].(map[string]interface{})
	if int32(opt["code"].(float64)) != 3 {
		t.Errorf("expected option code 3, got %v", opt["code"])
	}
}

func TestDhcp4SharedNetworks(t *testing.T) {
	spec := &keav1alpha1.KeaDhcp4ServerSpec{
		InterfacesConfig: keav1alpha1.InterfacesConfig{
			Interfaces: []string{testInterfaceEth0},
		},
		SharedNetworks: []keav1alpha1.SharedNetwork4{
			{
				Name:      testSharedNetwork,
				Interface: testInterfaceEth0,
				Subnet4: []keav1alpha1.Subnet4{
					{
						ID:     10,
						Subnet: "192.168.10.0/24",
						Pools: []keav1alpha1.Pool4{
							{Pool: "192.168.10.10 - 192.168.10.200"},
						},
					},
					{
						ID:     11,
						Subnet: "192.168.11.0/24",
						Pools: []keav1alpha1.Pool4{
							{Pool: "192.168.11.10 - 192.168.11.200"},
						},
					},
				},
			},
		},
	}

	renderer := NewDhcp4ConfigRenderer(spec)
	data, err := renderer.RenderJSON()
	if err != nil {
		t.Fatalf("RenderJSON failed: %v", err)
	}

	var root map[string]interface{}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	dhcp4 := root["Dhcp4"].(map[string]interface{})
	sn, ok := dhcp4["shared-networks"].([]interface{})
	if !ok {
		t.Fatal("expected shared-networks to be an array")
	}
	if len(sn) != 1 {
		t.Fatalf("expected 1 shared network, got %d", len(sn))
	}

	net := sn[0].(map[string]interface{})
	if net[fieldName] != testSharedNetwork {
		t.Errorf("expected name 'office-network', got %v", net[fieldName])
	}
	if net["interface"] != testInterfaceEth0 {
		t.Errorf("expected interface 'eth0', got %v", net["interface"])
	}

	netSubnets, ok := net["subnet4"].([]interface{})
	if !ok {
		t.Fatal("expected subnet4 in shared network")
	}
	if len(netSubnets) != 2 {
		t.Fatalf("expected 2 subnets in shared network, got %d", len(netSubnets))
	}
}

func TestDhcp4WithHA(t *testing.T) {
	heartbeat := int32(10000)
	maxResponse := int32(60000)
	autoFailover := true
	spec := &keav1alpha1.KeaDhcp4ServerSpec{
		InterfacesConfig: keav1alpha1.InterfacesConfig{
			Interfaces: []string{testInterfaceEth0},
		},
		HighAvailability: &keav1alpha1.HAConfig{
			ThisServerName:   testServerName1,
			Mode:             testHAModeLB,
			HeartbeatDelay:   &heartbeat,
			MaxResponseDelay: &maxResponse,
			Peers: []keav1alpha1.HAPeer{
				{
					Name:         testServerName1,
					URL:          testServer1URL,
					Role:         testRolePrimary,
					AutoFailover: &autoFailover,
				},
				{
					Name:         testServerName2,
					URL:          testServer2URL,
					Role:         testRoleStandby,
					AutoFailover: &autoFailover,
				},
			},
		},
	}

	renderer := NewDhcp4ConfigRenderer(spec)
	data, err := renderer.RenderJSON()
	if err != nil {
		t.Fatalf("RenderJSON failed: %v", err)
	}

	var root map[string]interface{}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	dhcp4 := root["Dhcp4"].(map[string]interface{})
	hooks, ok := dhcp4[testHooksLibrariesK].([]interface{})
	if !ok {
		t.Fatal("expected hooks-libraries in HA config")
	}
	if len(hooks) != 2 {
		t.Fatalf("expected 2 hooks (lease_cmds and ha), got %d", len(hooks))
	}

	// First hook should be lease_cmds
	hook0 := hooks[0].(map[string]interface{})
	if hook0["library"] != leaseCmdsHookLib {
		t.Errorf("expected first hook to be lease_cmds, got %v", hook0["library"])
	}

	// Second hook should be ha
	hook1 := hooks[1].(map[string]interface{})
	if hook1["library"] != haHookLib {
		t.Errorf("expected second hook to be ha, got %v", hook1["library"])
	}

	// Verify HA parameters nested in second hook
	params, ok := hook1["parameters"].(map[string]interface{})
	if !ok {
		t.Fatal("expected parameters in ha hook")
	}
	haArray, ok := params["high-availability"].([]interface{})
	if !ok {
		t.Fatal("expected high-availability array in parameters")
	}
	if len(haArray) != 1 {
		t.Fatalf("expected 1 HA config entry, got %d", len(haArray))
	}
	haConfig := haArray[0].(map[string]interface{})
	if haConfig["this-server-name"] != testServerName1 {
		t.Errorf("expected this-server-name 'server1', got %v", haConfig["this-server-name"])
	}
	if haConfig["mode"] != testHAModeLB {
		t.Errorf("expected mode 'load-balancing', got %v", haConfig["mode"])
	}

	peers, ok := haConfig["peers"].([]interface{})
	if !ok {
		t.Fatal("expected peers array in HA config")
	}
	if len(peers) != 2 {
		t.Fatalf("expected 2 peers, got %d", len(peers))
	}
}

func TestDhcp4WithDatabase(t *testing.T) {
	port := int32(3306)
	spec := &keav1alpha1.KeaDhcp4ServerSpec{
		InterfacesConfig: keav1alpha1.InterfacesConfig{
			Interfaces: []string{testInterfaceEth0},
		},
		LeaseDatabase: &keav1alpha1.DatabaseConfig{
			Type: keav1alpha1.DatabaseTypeMySQL,
			Name: testLeaseDBName,
			Host: testDBHost,
			Port: &port,
		},
	}

	renderer := NewDhcp4ConfigRenderer(spec)
	renderer.LeaseDBCreds = DBCredentials{User: testDBUser, Password: "kea_pass"}
	data, err := renderer.RenderJSON()
	if err != nil {
		t.Fatalf("RenderJSON failed: %v", err)
	}

	var root map[string]interface{}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	dhcp4 := root["Dhcp4"].(map[string]interface{})
	leaseDb, ok := dhcp4[testLeaseDatabaseK].(map[string]interface{})
	if !ok {
		t.Fatal("expected lease-database in config")
	}
	if leaseDb["type"] != dbTypeMySQL {
		t.Errorf("expected type 'mysql', got %v", leaseDb["type"])
	}
	if leaseDb[fieldName] != testLeaseDBName {
		t.Errorf("expected name 'kea_leases', got %v", leaseDb[fieldName])
	}
	if leaseDb["host"] != testDBHost {
		t.Errorf("expected host 'db.example.com', got %v", leaseDb["host"])
	}
	if int32(leaseDb["port"].(float64)) != 3306 {
		t.Errorf("expected port 3306, got %v", leaseDb["port"])
	}
	if leaseDb["user"] != testDBUser {
		t.Errorf("expected user 'kea_user', got %v", leaseDb["user"])
	}

	// Verify the MySQL hook library is automatically injected
	hooks, ok := dhcp4[testHooksLibrariesK].([]interface{})
	if !ok {
		t.Fatal("expected hooks-libraries when mysql lease-database is configured")
	}
	found := false
	for _, h := range hooks {
		hm := h.(map[string]interface{})
		if hm["library"] == "/usr/lib/kea/hooks/libdhcp_mysql.so" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected libdhcp_mysql.so in hooks-libraries for mysql lease database")
	}
}
