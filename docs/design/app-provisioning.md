# BrokerService app provisioning

## Overview

When a BrokerApp binds to a BrokerService, the service controller translates
the app's declared addresses and capabilities into broker configuration files,
packages them into Kubernetes Secrets, and mounts them into the broker pod.
The sidecar in the pod detects configuration reload, triggers a reconcile 
and reports back via status. The service controller then confirms the config
is live before marking the app as provisioned.

## Discovery

The BrokerApp controller evaluates `spec.serviceSelector` against available
BrokerServices. When a match is found and the service has capacity, the app
controller writes `status.Service` with the binding key (`namespace:serviceName`)
and an assigned port.

The BrokerService controller watches BrokerApp resources and uses a field index
on `status.service` to list all apps bound to it:

```
client.MatchingFields{AppServiceBindingField: bindingKey}
```

Apps without a `BoundSpec` (not yet bound) are skipped. The bound app list
drives the per-reconcile config generation.

## Address tracking

The service controller translates each app's `BoundSpec` into an `AddressTracker`
— a map of address names to per-address metadata:

| Spec field | Tracker effect |
|---|---|
| `spec.addresses[]` | Entry marked `isOwned`, routing type set |
| `capabilities[].producerOf[]` | `senderRoles[appIdentity]` added |
| `capabilities[].consumerOf[]` | `consumerRoles` (anycast) or `subscriberRoles` (multicast) |
| `consumerOf[].subscriptions[]` | FQQN entries (`address::subscription`) with subscriber role |

For deleting or unbinding apps, the tracker is returned empty so that all
previously-deployed addresses appear as drain candidates.

Cross-app references (e.g. app B produces to app A's address) are resolved
after all app trackers are built. `filterCrossAppRoles` drops permissions
for apps whose owner is no longer active.

## Secret generation

Two secrets are mounted into the broker pod via `Broker.Spec.ExtraMounts.Secrets`.
Both are projected into the pod at `/amq/extra/secrets/<secret-name>/`.

### App secret (`<service>-app-bp`)

Contains per-app configuration, with files keyed by `<namespace>-<appName>-<file>`:

| File | Content |
|---|---|
| `<app>-capabilities.json` | Address configurations (routing types, queue configs with enabled flags), security roles (send/consume permissions per role) |
| `<app>-acceptor.json` | Netty acceptor on the app's assigned port with mTLS, SASL EXTERNAL, JAAS realm referencing per-app cert users/roles |
| `<app>-tls.pemcfg` | PEM keystore config pointing to the operand cert |
| `<app>-<realm>-cert-users` | Maps `namespace/appName` to a regex matching the app's certificate CN |
| `<app>-<realm>-cert-roles` | Maps consumer/producer role names to the app identity |

The secret carries an annotation `arkmq.org/provisioned-apps` listing each
app as `namespace/name@generation`.

### Control-plane secret (`<service>-control-plane-bp`)

Contains broker-wide configuration shared across all apps:

| File | Content |
|---|---|
| `login.config` | JAAS login module configuration |
| `_security.config` | Security provider setup |
| `_http_server_authenticator-cert-users/roles` | Operator, prometheus, hawtio, and app identities for the HTTP authenticator realm |
| `_jolokia.config` | Jolokia agent mTLS configuration |
| `_prometheus_exporter_config` | Prometheus JMX exporter with per-app queue metrics rules and labels |
| `aa_rbac.json` | MBean RBAC security roles |
| `aa_restricted.json` | Broker configuration restrictions |

## Config verification

The sidecar in the broker pod watches config reload events on the broker. When it
detects a reload, it triggers a broker reconcile via a pod annotation. The reconcile
reports the data checksum of each external config secret to the Broker CR's `status.ExternalConfigs[]`.

The BrokerService controller's `resolveAppsProvisioned` compares the current
secret's data checksum against the broker-reported checksum:

```
currentChecksum := brokerproperties.DataChecksum(secret.Data)
if currentChecksum != appliedChecksum {
    // checksum mismatch — sidecar hasn't applied yet
}
```

When checksums match, `AppsProvisioned` is set to `True/Synced` and
`status.ProvisionedApps` is populated from the secret's annotation. Until
they match, the condition stays `False/WaitingForBroker`.

```
 ┌─────────────┐    secret     ┌──────────┐    projected    ┌─────────┐
 │ BrokerService│───updated───►│ K8s API  │────volume────►│ Sidecar │
 │  Controller  │              │  Server  │    refresh      │ in Pod  │
 └──────┬───────┘              └──────────┘                 └────┬────┘
        │                                                        │
        │  reads Broker CR                     reports checksum  │
        │◄───────────────────────────────────────────────────────┘
        │
        ▼
  AppsProvisioned = True
  (checksums match)
```

## Generation tracking

Each app's identity in the `provisioned-apps` annotation includes its bound
generation: `namespace/name@generation`. This tracks which version of the
app's spec has been fully applied.

During drain (addresses or subscriptions being removed), `provisionedAppIdentity`
holds the generation at the last fully-applied value by looking up the previously
stored entry in `instance.Status.ProvisionedApps`. The generation only advances
once all pending addresses are drained. This prevents the provisioned-apps
annotation from reflecting a spec change whose drain hasn't completed.

## Drain gating

When addresses are removed from an app's spec or the app is deleted,
`processAddressDrain` detects the removed entries by diffing the deployed
secret's capabilities against the current address tracker.

The Jolokia message-count check (to verify queues are empty) is gated by
two conditions:

1. **Entry-level freshness** — `partitionByDrainStatus` splits candidates
   into entries already tracked in `PendingEmpty` from a previous reconcile
   (safe to check) versus newly detected entries (skip until config is pushed).

2. **Config application** — `isDrainConfigApplied` checks that the broker
   has confirmed the latest secret checksum via `AppsProvisioned = True`.

Both conditions must be met before Jolokia is queried. This prevents checking
message counts before the broker has applied permission revocations or
subscription disabling.
