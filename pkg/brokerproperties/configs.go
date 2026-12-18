// Broker properties structs serialized to JSON via json.Marshal.
// Artemis parses these through ConfigurationImpl.parseFileProperties().
//
// Source of truth for the JSON structure:
//   - Test:     artemis-server/src/test/java/org/apache/activemq/artemis/core/config/impl/JsonConfigurationFullTest.java
//   - Fixture:  artemis-server/src/test/resources/broker-full-config.json
//
// See: https://github.com/apache/activemq-artemis
package brokerproperties

import (
	"crypto/tls"
	"encoding/json"
	"strings"

	configv1 "github.com/openshift/api/config/v1"
)

const (
	RoutingTypeAnycast   = "ANYCAST"
	RoutingTypeMulticast = "MULTICAST"

	SaslExternal        = "EXTERNAL"
	KeyStoreTypePEMCFG  = "PEMCFG"
	TrustStoreTypePEMCA = "PEMCA"

	ControlFlagRequired = "required"

	NettyAcceptorFactory    = "org.apache.activemq.artemis.core.remoting.impl.netty.NettyAcceptorFactory"
	TextFileCertLoginModule = "org.apache.activemq.artemis.spi.core.security.jaas.TextFileCertificateLoginModule"
)

type RolePermissions struct {
	View    bool `json:"view,omitempty"`
	Send    bool `json:"send,omitempty"`
	Consume bool `json:"consume,omitempty"`
	Manage  bool `json:"manage,omitempty"`
}

type QueueConfig struct {
	RoutingType string `json:"routingType"`
	Address     string `json:"address,omitempty"`
	Enabled     *bool  `json:"enabled,omitempty"`
}

type AddressConfiguration struct {
	RoutingTypes string                  `json:"routingTypes,omitempty"`
	QueueConfigs map[string]*QueueConfig `json:"queueConfigs,omitempty"`
}

func (a *AddressConfiguration) EnsureQueueConfig(name string) *QueueConfig {
	if a.QueueConfigs == nil {
		a.QueueConfigs = map[string]*QueueConfig{}
	}
	if a.QueueConfigs[name] == nil {
		a.QueueConfigs[name] = &QueueConfig{}
	}
	return a.QueueConfigs[name]
}

type CapabilitiesJSON struct {
	AddressConfigurations map[string]*AddressConfiguration       `json:"addressConfigurations,omitempty"`
	SecurityRoles         map[string]map[string]*RolePermissions `json:"securityRoles,omitempty"`
}

func (c *CapabilitiesJSON) EnsureAddressConfig(addressKey string) *AddressConfiguration {
	if c.AddressConfigurations[addressKey] == nil {
		c.AddressConfigurations[addressKey] = &AddressConfiguration{}
	}
	return c.AddressConfigurations[addressKey]
}

func (c *CapabilitiesJSON) EnsureSecurityRole(addressKey, roleKey string) *RolePermissions {
	if c.SecurityRoles[addressKey] == nil {
		c.SecurityRoles[addressKey] = map[string]*RolePermissions{}
	}
	if c.SecurityRoles[addressKey][roleKey] == nil {
		c.SecurityRoles[addressKey][roleKey] = &RolePermissions{}
	}
	return c.SecurityRoles[addressKey][roleKey]
}

var opensslVersionToBroker = map[configv1.TLSProtocolVersion]string{
	configv1.VersionTLS10: "TLSv1",
	configv1.VersionTLS11: "TLSv1.1",
	configv1.VersionTLS12: "TLSv1.2",
	configv1.VersionTLS13: "TLSv1.3",
}

var tlsVersionOrder = []configv1.TLSProtocolVersion{
	configv1.VersionTLS10,
	configv1.VersionTLS11,
	configv1.VersionTLS12,
	configv1.VersionTLS13,
}

var opensslVersionToGo = map[configv1.TLSProtocolVersion]uint16{
	configv1.VersionTLS10: tls.VersionTLS10,
	configv1.VersionTLS11: tls.VersionTLS11,
	configv1.VersionTLS12: tls.VersionTLS12,
	configv1.VersionTLS13: tls.VersionTLS13,
}

// BrokerTLSSpec holds pre-processed TLS protocols and ciphers derived from the
// OpenShift cluster-wide TLS security profile. It is not JSON-serialized itself;
// its values are copied into AcceptorParams fields and JVM argument strings.
type BrokerTLSSpec struct {
	Protocols string
	Ciphers   string
}

func (s *BrokerTLSSpec) ServerProtocolsJVMArg() string {
	if s == nil || s.Protocols == "" {
		return ""
	}
	return "-Djdk.tls.server.protocols=" + s.Protocols
}

// TLSProfileToBrokerSpec converts an OpenShift TLSProfileSpec into a BrokerTLSSpec,
// expanding MinTLSVersion into the full list of allowed protocol versions and
// filtering out TLS 1.3 cipher suites (prefixed "TLS_") that Artemis does not configure per-acceptor.
func TLSProfileToBrokerSpec(spec *configv1.TLSProfileSpec) *BrokerTLSSpec {
	goMinVersion := opensslVersionToGo[spec.MinTLSVersion]

	var brokerCiphers []string
	for _, name := range spec.Ciphers {
		if !strings.HasPrefix(name, "TLS_") {
			brokerCiphers = append(brokerCiphers, name)
		}
	}

	var brokerProtocols []string
	for _, v := range tlsVersionOrder {
		if opensslVersionToGo[v] >= goMinVersion {
			brokerProtocols = append(brokerProtocols, opensslVersionToBroker[v])
		}
	}

	return &BrokerTLSSpec{
		Protocols: strings.Join(brokerProtocols, ","),
		Ciphers:   strings.Join(brokerCiphers, ","),
	}
}

type AcceptorParams struct {
	SecurityDomain      string `json:"securityDomain"`
	Host                string `json:"host"`
	Port                int32  `json:"port"`
	SslEnabled          bool   `json:"sslEnabled"`
	NeedClientAuth      bool   `json:"needClientAuth"`
	SaslMechanisms      string `json:"saslMechanisms"`
	KeyStoreType        string `json:"keyStoreType"`
	KeyStorePath        string `json:"keyStorePath"`
	TrustStoreType      string `json:"trustStoreType"`
	TrustStorePath      string `json:"trustStorePath"`
	EnabledCipherSuites string `json:"enabledCipherSuites,omitempty"`
	EnabledProtocols    string `json:"enabledProtocols,omitempty"`
}

type AcceptorConfiguration struct {
	FactoryClassName string         `json:"factoryClassName"`
	Params           AcceptorParams `json:"params"`
}

type JaasModuleParams struct {
	TextFileDNRole string `json:"org.apache.activemq.jaas.textfiledn.role"`
	TextFileDNUser string `json:"org.apache.activemq.jaas.textfiledn.user"`
	BaseDir        string `json:"baseDir"`
	Reload         bool   `json:"reload"`
}

type JaasLoginModule struct {
	LoginModuleClass string           `json:"loginModuleClass"`
	ControlFlag      string           `json:"controlFlag"`
	Params           JaasModuleParams `json:"params"`
}

type JaasModules struct {
	Cert JaasLoginModule `json:"cert"`
}

type JaasRealmConfig struct {
	Modules JaasModules `json:"modules"`
}

type AcceptorJSON struct {
	AcceptorConfigurations map[string]*AcceptorConfiguration `json:"acceptorConfigurations"`
	JaasConfigs            map[string]*JaasRealmConfig       `json:"jaasConfigs"`
}

type addressSettingEntry struct {
	ConfigDeleteAddresses string `json:"configDeleteAddresses"`
	ConfigDeleteQueues    string `json:"configDeleteQueues"`
}

type restrictedConfig struct {
	Name                    string                         `json:"name"`
	CriticalAnalyzer        bool                           `json:"criticalAnalyzer"`
	LiteralMatchMarkers     string                         `json:"literalMatchMarkers"`
	AuthenticationCacheSize int                            `json:"authenticationCacheSize"`
	MessageCounterEnabled   bool                           `json:"messageCounterEnabled"`
	JournalDirectory        string                         `json:"journalDirectory"`
	BindingsDirectory       string                         `json:"bindingsDirectory"`
	LargeMessagesDirectory  string                         `json:"largeMessagesDirectory"`
	PagingDirectory         string                         `json:"pagingDirectory"`
	AddressSettings         map[string]addressSettingEntry `json:"addressSettings"`
}

func RestrictedConfigData(brokerName string) ([]byte, error) {
	return json.Marshal(restrictedConfig{
		Name:                   brokerName,
		LiteralMatchMarkers:    "()",
		JournalDirectory:       "/app/data",
		BindingsDirectory:      "/app/data/bindings",
		LargeMessagesDirectory: "/app/data/largemessages",
		PagingDirectory:        "/app/data/paging",
		AddressSettings: map[string]addressSettingEntry{
			"#": {
				ConfigDeleteAddresses: "FORCE",
				ConfigDeleteQueues:    "FORCE",
			},
		},
	})
}

type rbacConfig struct {
	SecurityRoles map[string]map[string]map[string]bool `json:"securityRoles"`
}

func RBACConfigData() ([]byte, error) {
	return json.Marshal(rbacConfig{
		SecurityRoles: map[string]map[string]map[string]bool{
			"mops.broker.getStatus": {"status": {"view": true}},
			// for drain checks
			"mops.mbeanserver.queryNames":              {"metrics": {"view": true}},
			"mops.mbeanserver.queryMBeans":             {"metrics": {"view": true}},
			"mops.broker":                              {"metrics": {"view": true}},
			"mops.broker.getTotalMessageCount":         {"metrics": {"view": true}},
			"mops.broker.getTotalMessagesAcknowledged": {"metrics": {"view": true}},
			"mops.broker.getTotalMessagesAdded":        {"metrics": {"view": true}},
		},
	})
}
