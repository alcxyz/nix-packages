**History of** [ADR-0006](../0006-runtime-configured-nix-deploy.md): text replaced on 2026-10-31 and 2026-12-28.

# ADR-0006: Runtime-configured nix-deploy

## Text replaced on 2026-10-31 (phase 3)

The `triage` row of the inventory table, before deploy read its
`agentCommand` to offer triage (ADR-0016 phase 3):

| `triage` | object, optional | Read only by `nixfleet triage` (ADR-0016), which validates only this object, so an error elsewhere in the inventory does not stop it, and an inventory it cannot read only skips the launch. `agentCommand`: non-empty array of non-empty strings, the agent CLI's argv, to which triage appends one prompt argument; `inputCheckouts`: object of flake input name to the local checkout of that operator-owned input; `playbookAddendum`: path of a private Markdown playbook addendum. All three are optional; paths may start with `~/` and must be absolute after that; other fields are rejected. Missing checkouts or addendum only warn; leave the object out to write the context without launching an agent |

## Row replaced on 2026-12-28: fleets without a cluster

> | `kubernetesContext` | string, optional | kubeconfig context of the cluster of `kubernetesNodes`, used for every cluster read and node step of `nixfleet status`, `reboot`, `off` and `on`; default empty (the current context) |

## Rows replaced on 2026-12-28: the Kubernetes node policy

> | `kubernetesNodes` | unique string array, optional | Known hosts that are Kubernetes nodes, each node named like its host; `nixfleet reboot` reboots them behind the node gates and refuses a cluster node missing here (ADR-0010); default `[]` |
> | `kubernetesContext` | string, optional | kubeconfig context of the cluster of `kubernetesNodes`, used for every cluster read and node step of `nixfleet status`, `reboot`, `off` and `on`; default empty (the current context, or no cluster at all when `kubernetesNodes` is empty too) |
> | `kubernetesCorePriorityClass` | string, optional | PriorityClass of the cluster's core services; `nixfleet reboot` reboots nodes holding fewer of its single-Pod workloads first (ADR-0010); a lowercase DNS subdomain; default empty (none count) |
