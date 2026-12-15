# Data-plane service: per-app vs shared

## Context

Each BrokerApp bound to a BrokerService is assigned a unique acceptor port on the
broker. External clients reach their acceptor through a Kubernetes Service +
Ingress (or Route). The question is who creates that Service and how it is
structured.

Two options:

## Option A: one Service per app

Each BrokerApp gets its own ClusterIP Service exposing only its assigned port.
The BrokerService controller creates and deletes it as part of the app lifecycle.

**Advantages**

- **Isolation** — an app's port assignment is not visible to other apps.
  `kubectl get svc` for one tenant reveals nothing about another.
- **Independent lifecycle** — disabling or draining a single app means deleting
  or modifying one Service. No coordination with other apps' traffic.
- **Selector flexibility** — each Service can carry app-specific labels or
  annotations (rate limits, topology hints) without affecting others.
- **Scale-out ready** — when multiple Broker CRs back one BrokerService, a
  per-app Service can pin its selector to a specific broker if needed.

**Disadvantages**

- **More resources** — N apps produce N Services, N EndpointSlices, N Ingresses.
  Each is small, but the count grows linearly.
- **Cleanup surface** — the controller must garbage-collect Services when an app
  unbinds. Finaliser or owner-reference mechanics are needed.

## Option B: shared ClusterIP Service with a port per app

The BrokerService controller creates a ClusterIP Service (`serviceName`) with a
named port for each bound app. Ingresses reference this single Service with
different port numbers. The service is only created once at least one app is
bound (a ClusterIP service requires at least one port).

**Advantages**

- **Fewer resources** — one Service regardless of app count. Simpler to reason
  about and monitor.
- **No extra cleanup** — removing an app just removes its port from the existing
  Service spec; no object to delete.
- **Ingress compatibility** — a ClusterIP Service works reliably with nginx
  Ingress SSL passthrough. Headless services have endpoint discovery races that
  cause SSL passthrough to fail or hang on nginx-ingress-controller.
- **Scales comfortably** — 100 apps means 100 ports on one Service, well within
  Kubernetes limits.

**Disadvantages**

- **Port information leakage** — every app's assigned port is visible on the
  shared Service. In practice this is limited: the Service lives in the
  BrokerService's namespace, so cross-namespace apps cannot see it without
  explicit RBAC. The concern is mainly for co-located apps in the same namespace.
- **Port name constraints** — Kubernetes port names must be unique within a
  Service, at most 15 characters, and start with a letter. App identities
  (namespace-name) can exceed this, so port names must be synthetic (e.g.
  `tcp-61616`), losing the app identity link.

## Recommendation

**Option B (shared ClusterIP Service)** is preferred.

The simplicity argument wins: one resource instead of N, no garbage-collection
machinery, and the BrokerService controller already reconciles this service on
every app change — adding ports is one more field in the same reconcile, not a
separate operation.

The lifecycle concern is weaker than it appears: disabling an app's external
access is really about removing its Ingress/Route, not its Service port. A port
on the shared service is harmless without a route pointing at it.

The port visibility concern is mitigated by namespace isolation: cross-namespace
apps cannot see the BrokerService's namespace without explicit RBAC.

The per-app service's main remaining advantage — selector pinning for scale-out —
is a future concern that can be solved at the routing layer when N>1 brokers
arrive, without changing the Service model.

## Cross-namespace considerations

BrokerApps can bind from any namespace the BrokerService's `AppSelectorExpression`
allows. The data-plane Service lives in the **BrokerService's namespace** because
a Kubernetes Service can only select pods in its own namespace, and the broker
pods run there.

### Namespace placement

```
 BrokerService namespace          App namespace (other-ns)
 ┌──────────────────────┐         ┌──────────────────────┐
 │ BrokerService        │         │ BrokerApp (beta)     │
 │ Broker CR (-0)       │         │                      │
 │ broker pod (-0-0)    │         │                      │
 │                      │         │                      │
 │ data-plane Service ──┼── selects broker pod            │
 │   port: tcp-61616    │ (alpha) │                      │
 │   port: tcp-61617    │ (beta)  │                      │
 │                      │         │                      │
 │ Ingress (beta) ──────┼── backends to Service:tcp-61617 │
 └──────────────────────┘         └──────────────────────┘
```

The data-plane Service, its Ingresses, and all broker pods live in the
BrokerService's namespace. Cross-namespace apps connect via the Ingress hostname.

### Ingress routing

Standard Kubernetes Ingress can only reference a Service in its own namespace.
Ingresses for all apps live in the BrokerService's namespace, referencing the
shared data-plane Service with the app's port.

Gateway API (`TLSRoute` + `ReferenceGrant`) supports cross-namespace Service
references, which would allow a route in the app's namespace to target the
data-plane Service in the BrokerService's namespace. This is a future option but
not required for the initial implementation.

### Visibility

An app in another namespace cannot see the data-plane Service without
cross-namespace RBAC. The BrokerService controller owns it, so the app does not
need direct access. The app only needs to know its ingress hostname (or route) to
connect, which the BrokerApp status can surface.
