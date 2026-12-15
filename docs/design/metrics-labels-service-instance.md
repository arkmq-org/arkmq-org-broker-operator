# Metrics labels: service vs instance

## Problem

The prometheus exporter currently emits a single `broker` label on queue/address
metrics, set to the Broker CR name (e.g., `core-prd-0`). This is an internal
implementation detail — users create a BrokerService named `core-prd` and
shouldn't need to know about the `-0` suffix.

More importantly, two upcoming multi-broker scenarios need distinct labels:

### Leader/follower (HA)

A BrokerService creates two Broker CRs: `<name>-0` (leader) and `<name>-0s`
(follower). Both expose a metrics endpoint. The follower is passive — it should
not report address/queue metrics. A `service` label lets dashboards group both
under the same BrokerService; an `instance` label distinguishes leader from
follower for ops visibility.

### Elastic scale-out

A BrokerService creates Broker CRs `<name>-0` through `<name>-N`. All are
active; an address may exist on multiple brokers. Without an `instance` label,
per-broker distribution is invisible. Without a `service` label, aggregating
across the service requires knowing all instance names.

## Proposed labels

| Label | Value | Source | Purpose |
|---|---|---|---|
| `brokerservice` | BrokerService name (`core-prd`) | added by exporter config relabeling | user-facing, stable across scale events |
| `broker` | Broker CR name (`core-prd-0`) | JMX broker name (existing) | per-instance, distinguishes replicas |

The existing `broker` label stays — it already carries the instance identity.
A new `brokerservice` label is added, set to the BrokerService name. For
standalone Broker CRs (not managed by a BrokerService), `brokerservice` is
omitted or set to the Broker CR name.

## Changes needed

### 1. Prometheus exporter config (`brokerservice_controller.go`)

The exporter config template already emits per-queue rules with custom labels
(`namespace`, `brokerapp`). Add `brokerservice: <serviceName>` to the same
label block.

### 2. Standalone Broker exporter config (`broker_controller.go`)

For Broker CRs not owned by a BrokerService, either omit `brokerservice` or
set it equal to `broker`. Check whether the Broker CR has the
`LabelBrokerService` label to decide.

### 3. E2E test: multi-tenant metrics (`brokerservice_mqtt_test.go`)

The existing multi-tenant test asserts `brokerapp` and `namespace` labels.
Extend it to also assert `brokerservice`.

### 4. E2E test: leader/follower metrics (new)

Validate that the leader reports address metrics with both labels, and the
follower's metrics endpoint returns no address series.

### 5. E2E test: elastic scale-out metrics (new)

Validate that two active brokers under one BrokerService both report address
metrics with the same `brokerservice` label but different `broker` labels.

### 6. Tutorial queries

Update `max by (broker)` queries to `max by (brokerservice)` where the intent
is to identify the service, not the instance.

## Verification

- Unit tests for exporter config generation
- E2E multi-tenant test asserts the new label
- Leader/follower and elastic test cases validate the two-label model
- Tutorial CI passes with updated queries
