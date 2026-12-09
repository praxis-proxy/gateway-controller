# Listener TLS certificates

Terminate TLS on a listener with a `kubernetes.io/tls` Secret, and rotate the
certificate without editing the `Proxy` or restarting its pods.

## Reference a certificate

Create the Secret in the Proxy's namespace:

```bash
kubectl -n default create secret tls gateway-tls \
  --cert=./tls.crt --key=./tls.key
```

Reference it from the listener:

```yaml
listeners:
  - name: https
    port: 8443
    tls:
      certificateRef:
        name: gateway-tls
    filterChains: ["main"]
```

The Secret must be in the Proxy's namespace and carry both `tls.crt` and
`tls.key`. The controller reads those keys directly from the API server on each
reconciliation; it never copies them into the generated ConfigMap, the Proxy's
status, events or logs. The pod mounts the Secret read-only.

## Rotation

Update the Secret in place and the running proxy picks the new certificate up
on its own:

```bash
kubectl -n default create secret tls gateway-tls \
  --cert=./new.crt --key=./new.key --dry-run=client -o yaml \
  | kubectl apply -f -
```

The controller needs nothing else — no annotation and no edit to the Proxy —
so a certificate issuer that writes to the Secret, such as cert-manager,
renews a listener certificate unattended. Whether a restart is needed as well
depends on the runtime image; see below.

Three independent steps carry the new material to the listener:

| Step | What happens |
| --- | --- |
| Controller | A watch on Secret metadata enqueues every Proxy whose listeners reference the Secret, and reconciliation re-resolves it and updates `ResolvedRefs`. |
| kubelet | The projected Secret volume in the running pod refreshes to the new contents. |
| Praxis | The listener rereads the certificate from disk and serves it. |

Only the first is the controller's work, and it is the fastest of the three.
Expect the rotation to take **one to two minutes** end to end, dominated by the
kubelet's volume refresh period; the controller is not the latency. Connections
already established keep the certificate they were negotiated with until they
close.

The pods do not roll. A certificate change leaves the pod template's
`praxis.io/startup-revision` annotation untouched, so neither the Deployment nor
the serving pod is replaced, and the proxy keeps serving throughout.

Rereading the certificate is a property of the runtime image your Proxy
references, not something the controller does. The behaviour above is verified
against the image the AI Gateway layer renders by default, which the e2e suite
exercises. `spec.image` is yours to choose: if the runtime you reference does
not reread its certificate files, the Secret update still reaches the pod's
volume, but serving the new certificate needs fresh pods. Delete them:

```bash
kubectl -n default delete pod -l app.kubernetes.io/instance=my-proxy
```

Delete the pods rather than running `kubectl rollout restart`. The controller
owns the Deployment's pod template and rewrites it whole on the next
reconcile, which removes the `kubectl.kubernetes.io/restartedAt` annotation a
restart adds — and because the controller watches the Deployment, that
reconcile can land before the restart has replaced anything, leaving the
original pods running. Deleting pods is not undone: the ReplicaSet recreates
them, and each replacement mounts the current Secret. Confirm with
`kubectl -n default get pods -l app.kubernetes.io/instance=my-proxy`, whose
`AGE` column should show pods younger than the rotation.

## Troubleshooting

- A missing Secret, or one lacking `tls.crt` or `tls.key`, reports
  `ResolvedRefs=False` naming the listener and what is absent. The message never
  contains certificate or key material. Creating or correcting the Secret clears
  the condition within seconds, without touching the Proxy.
- A Proxy that was serving before the Secret was deleted keeps serving its last
  published configuration while `ResolvedRefs` is `False`.
- If `ResolvedRefs` is `True` but clients still see the old certificate, check
  what the pod has on disk rather than what the API server holds. The runtime
  image ships no `openssl`, so read the mounted certificate out of the
  container and inspect it locally (this needs `openssl` on your own machine):

  ```bash
  kubectl -n default exec deploy/my-proxy -- \
    cat /etc/praxis/tls/https/tls.crt | openssl x509 -noout -dates -subject -issuer
  ```

  The path is `/etc/praxis/tls/<listener-name>/tls.crt`. If it still holds the
  old certificate, the kubelet has not refreshed the volume yet — wait. If it
  holds the new one and clients still receive the old, the connection predates
  the rotation, or the runtime has not rereaded the file; deleting the pods
  applies it, as above.

Inspect the Proxy's conditions:

```bash
kubectl -n default get proxies.praxis.io my-proxy -o yaml
```
