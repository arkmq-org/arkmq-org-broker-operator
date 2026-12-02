# Pipeline topology as metrics

## Problem

The broker's series describe queues: depth, consumers, size, each filed in the
namespace of the app that owns the queue (see
[cross-namespace scraping](cross-namespace-scraping.md)). They do not say which
app produces to an address, nor which app consumes from an anycast queue: that
lives in the BrokerApps, in `status.boundSpec`. A dashboard can chart queues; it
cannot draw the pipeline they form, apps and addresses joined by arrows, with
the numbers on it.

The operator already walks every bound app's capabilities on each BrokerService
reconcile, to decide which namespace each queue is filed in. The same walk
yields the pipeline.

## Decision: the operator exports the flows it bound

The operator's own metrics endpoint serves two info series, value `1`, computed
from the apps a BrokerService has bound. Nothing is interpreted that the
operator did not already resolve to bind them.

### Flows

One flow per address an app references in a capability, per role:

```
brokerservice_flow_info{
  namespace,                        # audience, see below
  service_namespace, service, broker,
  app_namespace, app, role,         # the declaring app; role is produce or consume
  owner_namespace, owner_app,       # the app that declares the address
  address, queue
} 1
```

- `broker` is the broker name the exporter rules use, so a flow joins the
  queue series `on(broker, address, queue)`.
- `queue` is the address for an anycast flow, and the subscription queue for a
  multicast consume. A multicast produce goes to the address, not to a queue,
  and carries no `queue` label.
- The owner is resolved as for the queue labels: the app named in the
  `AddressRef`, or the declaring app itself. For a multicast consume the owner
  is the address's, while the subscription queue, and its series, belong to the
  subscriber.

### Addresses and their gates

```
brokerservice_address_info{
  namespace,                        # audience
  service_namespace, service, broker,
  owner_namespace, owner_app,
  address, pub_sub,
  producer_gate, consumer_gate      # the CEL expressions, verbatim
} 1
```

The gates are shown, not evaluated. `consumerOfAppSelector:
"app.metadata.namespace in ['acme-ident', 'acme-notify']"` admits apps nobody
has written yet; enumerating them would mean evaluating every gate against
every app and namespace, and re-evaluating on every label change, which is a
policy engine the operator does not run. Who may use an address is the
expression; who does is the flows.

### Who sees what

A flow concerns three parties: the app that declares it, the app that owns the
address, and the service that carries it. Each flow is filed once in each
distinct namespace among `service_namespace`, `owner_namespace` and
`app_namespace`; `namespace` names the audience, and is the only label the
query path enforces. An address is filed in its owner's and its service's
namespaces, and in the namespace of every app with a flow on it.

On the tutorial's production service:

| Flow | service (`acme-platform`) | `acme-enroll` | `acme-ident` | `acme-notify` |
|---|---|---|---|---|
| capture → `ENROLL.IN` | ✓ | ✓ | | |
| `ENROLL.IN` → scorer | ✓ | ✓ | | |
| scorer → `IDENT.REQUEST` | ✓ | ✓ | | |
| `IDENT.REQUEST` → matcher | ✓ | ✓ owner | ✓ declarer | |
| matcher → `IDENT.RESULTS` | ✓ | | ✓ | |
| `IDENT.RESULTS::registry` → registry-sync | ✓ | | ✓ | |
| `IDENT.RESULTS::notifier` → notifier | ✓ | | ✓ owner | ✓ declarer |

The service's namespace holds its whole pipeline; an address owner sees who
produces to its addresses and who consumes from them; an app sees the flows it
declared.

A query through a namespace-enforcing path sees each flow once. A reader of
every namespace sees a flow up to three times and counts it once with
`group without (namespace) (...)`.

### Topology is copied, numbers are not

Copying a queue's series into other namespaces was set aside (option F of
cross-namespace scraping): a queue has one owner, and access to the owner's
namespace says who may read it. A flow has no single owner; it is a relation
the three parties each entered. Copying it discloses that the relation exists,
which each party already knows, and no tenant data.

The numbers stay where they are filed. A view of the pipeline queries the
topology in its own namespace, and the queue series in every namespace its
viewer may read:

- the service owner reads the namespaces of the apps bound to the service
  (`status.provisionedApps`);
- an app owner reads its own, and the owner's namespace of a queue it consumes
  from, when granted;
- where read access is missing, the node is drawn without numbers.

### Lifecycle

A custom collector holds the flows and addresses of each BrokerService, keyed
by service. A reconcile that binds apps replaces that service's entry in one
assignment; deleting the service removes it, next to `DeleteServiceMetrics`. A
scrape sees one reconcile's pipeline or the next, never a half-updated one,
which a `GaugeVec` cleared with `DeletePartialMatch` and refilled would expose.

Only bound flows are exported: what the operator applied, not what an app asks
for. An app the operator refused has no flow.

With leader election, a standby replica serves no flows. After a failover the
previous leader's series go stale and the new one fills its collector on its
first reconciles.

### Scrape wiring

The flows are not scraped by the BrokerServices' monitors but by one in the
operator's namespace, with `honorLabels: true`, so `namespace` keeps the
audience instead of being renamed `exported_namespace` and filtered out by the
query path.

`honorLabels` lets a target file series in any namespace, which is why
cross-namespace scraping keeps tenants from writing to a BrokerService's
namespace. The operator's namespace is held by the one party already granted
cluster-wide access, and the namespaces it claims are the ones it decided.

The endpoint carries every tenant's flows and gates, so it is served over TLS
and authorised: controller-runtime's secure serving with its authentication and
authorisation filter, the scraper's identity granted `get` on the non-resource
URL `/metrics`. It is not readable by any pod that reaches the port.

The platform requirements of cross-namespace scraping apply to the operator's
namespace as they do to a BrokerService's, and the Prometheus scraping it is
read through the same query path as the queue series, behind the same
namespace enforcement.

With `honorLabels`, `brokerservice_apps_provisioned`, labelled with the
service's namespace, is filed there and read by the service owner. The
controller's own series carry no `namespace` and stay in the operator's.

When the operator is down, the flows go stale while the queues keep reporting:
the pipeline is a view of what the operator applied, and empties with it. An
operator watching some namespaces only exports the services it watches; each
such operator's namespace is scraped.

### Rates

The exporter renders four attributes per app queue: `MessageCount`,
`ConsumerCount`, `DeliveringCount` and `PersistentSize`. Rates on the pipeline
need `MessagesAdded` and `MessagesAcknowledged` as well:

- the acknowledged rate of a queue is the rate of the consume flow reading it;
- the added rate of an address is the sum of its producers'. It belongs on the
  address: with two producers, no series tells their shares apart.

### Drawing it

Topology and numbers are drawn apart, because they have different audiences: a
viewer sees every flow it is party to, and only the numbers of the namespaces
it may read. Numbers drawn on the graph would mix the two: a node whose queue
the viewer may not read shows nothing that tells it from an empty one, and a
topic's total sums only the subscriptions the viewer may read.

The graph is one per BrokerService, a Grafana Node Graph panel repeated over
the `service` values the viewer's datasource returns. It takes a frame of
nodes and a frame of edges, built from instant queries with `label_join` for
the identifiers:

- app nodes from the flows' `app_namespace` and `app`;
- queue nodes from the flows on anycast addresses, subscription nodes from the
  consume flows on multicast ones, topic nodes from the multicast addresses;
- produce edges from app to address, consume edges from queue to app, and an
  edge from a topic to each of its subscriptions;
- each node names the namespace its numbers are filed in: the address owner's
  for a queue or a topic, the subscriber's for a subscription.

The numbers are tables of the queue series, one per namespace the viewer
picks, each read through that namespace's own access. A node links to the
table of the namespace it names.

### Caveats

- The series names and labels are a contract as soon as a dashboard or the
  console reads them.
- A graph is selected by service name; two BrokerServices of the same name in
  different namespaces need `service_namespace` in the selection too.
- No grouping: a Node Graph draws flat nodes. Namespaces and owning apps are
  colours and titles, not boxes.
- Read access is per namespace. An app owner granted the owner's namespace of a
  queue it consumes reads every queue filed there.
- A refused claim, and an app a gate would admit but that declares nothing,
  are policy, not traffic. They stay in the console, which evaluates gates
  against the apps it can list.

## Options considered

### A. Rules in the broker's exporter

One rule per flow, emitting a series with a fixed value on the queue's MBean.
**Rejected:** the exporter stops at the first rule matching an attribute, so a
queue's attribute carries one label set, and a queue with several flows cannot
express them.

### B. A flow list in the BrokerService status, exported by kube-state-metrics

**Rejected:** it grows and rewrites the status on every binding change, and
needs kube-state-metrics configured for a custom resource, which a cluster's
platform instance, OpenShift's in particular, does not let a tenant do.

### C. The gates, evaluated

Export every app a gate admits. **Rejected:** a gate is a rule over apps and
namespaces, including ones not created yet; evaluating it means watching every
namespace and app, and N × M series.

### D. Queue series copied into the service's namespace

A recording rule per service would file every app queue again in the service's
namespace, so one query draws the service's pipeline with its numbers.
**Set aside** for the reason option F of cross-namespace scraping was: the
service owner already reads the namespaces of its apps.

### E. A hand-drawn Grafana canvas

Boxes and arrows placed by hand, bound to queue queries. **Rejected** as a
design, kept as a fallback for a fixed demo: it does not follow the
BrokerApps.
