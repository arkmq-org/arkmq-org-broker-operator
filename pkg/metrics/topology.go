package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Flow is an app producing to or consuming from an address bound on a service.
type Flow struct {
	AppNamespace   string
	App            string
	Role           string
	OwnerNamespace string
	OwnerApp       string
	Address        string
	// Queue is empty for a multicast produce, which goes to the address.
	Queue string
}

// Address is an address declared by an app bound on a service, with its gates.
type Address struct {
	OwnerNamespace string
	OwnerApp       string
	Address        string
	PubSub         bool
	ProducerGate   string
	ConsumerGate   string
}

type serviceKey struct{ namespace, name string }

type serviceTopology struct {
	broker    string
	flows     []Flow
	addresses []Address
}

// topologyCollector serves the pipeline of each service, filed once in each
// namespace party to a flow: the service's, the address owner's and the
// declaring app's.
type topologyCollector struct {
	mu       sync.RWMutex
	services map[serviceKey]serviceTopology
	flow     *prometheus.Desc
	address  *prometheus.Desc
}

var topology = &topologyCollector{
	services: map[serviceKey]serviceTopology{},
	flow: prometheus.NewDesc("brokerservice_flow_info",
		"An app producing to or consuming from an address bound on the service",
		[]string{"namespace", "service_namespace", "service", "broker",
			"app_namespace", "app", "role", "owner_namespace", "owner_app", "address", "queue"}, nil),
	address: prometheus.NewDesc("brokerservice_address_info",
		"An address declared on the service, with the CEL gates of its owner",
		[]string{"namespace", "service_namespace", "service", "broker",
			"owner_namespace", "owner_app", "address", "pub_sub", "producer_gate", "consumer_gate"}, nil),
}

func init() {
	metrics.Registry.MustRegister(topology)
}

// SetServiceTopology replaces the pipeline served for a service.
func SetServiceTopology(name, namespace, broker string, flows []Flow, addresses []Address) {
	topology.mu.Lock()
	defer topology.mu.Unlock()
	topology.services[serviceKey{namespace, name}] = serviceTopology{broker: broker, flows: flows, addresses: addresses}
}

func deleteServiceTopology(name, namespace string) {
	topology.mu.Lock()
	defer topology.mu.Unlock()
	delete(topology.services, serviceKey{namespace, name})
}

func (c *topologyCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.flow
	ch <- c.address
}

func (c *topologyCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for key, svc := range c.services {
		addressAudiences := map[Address]map[string]bool{}
		for _, a := range svc.addresses {
			addressAudiences[a] = audiences(key.namespace, a.OwnerNamespace)
		}
		for _, f := range svc.flows {
			for ns := range audiences(key.namespace, f.OwnerNamespace, f.AppNamespace) {
				ch <- prometheus.MustNewConstMetric(c.flow, prometheus.GaugeValue, 1,
					ns, key.namespace, key.name, svc.broker,
					f.AppNamespace, f.App, f.Role, f.OwnerNamespace, f.OwnerApp, f.Address, f.Queue)
			}
			for a, seen := range addressAudiences {
				if a.Address == f.Address && a.OwnerNamespace == f.OwnerNamespace && a.OwnerApp == f.OwnerApp {
					seen[f.AppNamespace] = true
				}
			}
		}
		for a, seen := range addressAudiences {
			pubSub := "false"
			if a.PubSub {
				pubSub = "true"
			}
			for ns := range seen {
				ch <- prometheus.MustNewConstMetric(c.address, prometheus.GaugeValue, 1,
					ns, key.namespace, key.name, svc.broker,
					a.OwnerNamespace, a.OwnerApp, a.Address, pubSub, a.ProducerGate, a.ConsumerGate)
			}
		}
	}
}

func audiences(namespaces ...string) map[string]bool {
	set := make(map[string]bool, len(namespaces))
	for _, ns := range namespaces {
		set[ns] = true
	}
	return set
}
