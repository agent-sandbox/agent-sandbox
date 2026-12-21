# FAQ

## Worker Pods are rejected by Pod Security

Most clusters need nothing here. Read on only if Worker Pods are not created and the events or the WorkerScaler log name Pod Security, PodSecurityPolicy or an OpenShift SCC.

Worker Pods are not privileged, but they start gVisor, so they add 10 capabilities and run with seccomp and AppArmor `Unconfined`. Kubernetes Pod Security Admission allows this only at the `privileged` level. A namespace without a `pod-security.kubernetes.io/enforce` label is not restricted, unless the cluster sets a stricter default.

Where Pod Security Admission is enforced (Kubernetes 1.25 or later), allow the `privileged` level in the namespace:

```shell
kubectl label namespace agent-sandbox pod-security.kubernetes.io/enforce=privileged
```

- Kubernetes before 1.25 with PodSecurityPolicy: add a policy that allows these capabilities and the `Unconfined` seccomp and AppArmor profiles, and grant it to the ServiceAccount `default` in the namespace, which the Worker Pods use.
- OpenShift: grant the ServiceAccount `default` in the namespace an SCC with the same permissions.

The Worker Pod's security settings are in the `podTemplate` of `workerScaler.json` in [deploy/agent-sandbox.yaml](../deploy/agent-sandbox.yaml). What each setting is for: [03 Workerlet §2](03-workerlet.md).
