# OpenRiti Argo Module Helm Chart

This chart is a scaffold for the Argo workflow engine module. It captures
the module's Kubernetes resources and configuration shape; it does not include a
working adapter implementation.

The chart currently lays out:

- An adapter Deployment and Service, with `/healthz` probe placeholders.
- A ConfigMap for the engine name, listener address, capabilities, and Argo namespace.
- Optional references to existing Kubernetes Secrets through `adapter.secretRefs`.
- A ServiceAccount, namespace-scoped Role and RoleBinding for Argo run resources.
- An optional Ingress and NetworkPolicy.

The Argo Workflows controller and its run resources are expected to be provided by
the workflow plane's Argo installation. The adapter image is a placeholder. The
RBAC rules, routing, probes, and policy should be reviewed when the adapter is
implemented and its actual API needs are known.
