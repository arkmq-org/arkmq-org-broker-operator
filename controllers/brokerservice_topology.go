package controllers

import (
	broker "github.com/arkmq-org/arkmq-org-broker-operator/v2/api/v1beta2"
	servicemetrics "github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/metrics"
)

// serviceTopology lists the flows and addresses of the apps bound on a
// service, from their bound specs, resolving owners as queueOwners does.
func serviceTopology(validApps []broker.BrokerApp) ([]servicemetrics.Flow, []servicemetrics.Address) {
	type addressKey struct{ namespace, app, address string }
	declared := map[addressKey]servicemetrics.Address{}
	var addresses []servicemetrics.Address
	for i := range validApps {
		app := &validApps[i]
		if app.Status.BoundSpec == nil {
			continue
		}
		for _, a := range app.Status.BoundSpec.Spec.Addresses {
			address := servicemetrics.Address{
				OwnerNamespace: app.Namespace,
				OwnerApp:       app.Name,
				Address:        a.Address,
				PubSub:         isMulticastAddress(a.PubSub, a.Subscriptions),
				ProducerGate:   a.ProducerOfAppSelector,
				ConsumerGate:   a.ConsumerOfAppSelector,
			}
			declared[addressKey{app.Namespace, app.Name, a.Address}] = address
			addresses = append(addresses, address)
		}
	}

	seen := map[servicemetrics.Flow]bool{}
	var flows []servicemetrics.Flow
	add := func(f servicemetrics.Flow) {
		if !seen[f] {
			seen[f] = true
			flows = append(flows, f)
		}
	}
	for i := range validApps {
		app := &validApps[i]
		if app.Status.BoundSpec == nil {
			continue
		}
		for _, capability := range app.Status.BoundSpec.Spec.Capabilities {
			for role, refs := range map[string][]broker.AddressRef{"produce": capability.ProducerOf, "consume": capability.ConsumerOf} {
				for _, ref := range refs {
					f := servicemetrics.Flow{
						AppNamespace:   app.Namespace,
						App:            app.Name,
						Role:           role,
						OwnerNamespace: app.Namespace,
						OwnerApp:       app.Name,
						Address:        ref.Address,
					}
					if ref.AppName != "" {
						f.OwnerApp = ref.AppName
						if ref.AppNamespace != "" {
							f.OwnerNamespace = ref.AppNamespace
						}
					}
					multicast := isMulticastAddress(ref.PubSub, ref.Subscriptions)
					if ref.PubSub == nil && len(ref.Subscriptions) == 0 {
						multicast = declared[addressKey{f.OwnerNamespace, f.OwnerApp, ref.Address}].PubSub
					}
					switch {
					case !multicast:
						f.Queue = ref.Address
						add(f)
					case role == "consume" && len(ref.Subscriptions) > 0:
						for _, subscription := range ref.Subscriptions {
							f.Queue = subscription
							add(f)
						}
					default:
						add(f)
					}
				}
			}
		}
	}
	return flows, addresses
}
