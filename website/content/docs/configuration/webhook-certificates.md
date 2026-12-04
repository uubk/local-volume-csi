---
title: Webhook certificates
weight: 4
---

## Webhook certificates

The [admission webhook](/docs/architecture/components/#admission-webhook) is
served by the controller over TLS. By default the controller creates the
certificate itself; cert-manager can issue it instead.

### Self-signed (default)

At startup the controller reuses the `local-volume-csi-webhook-cert` Secret
if its keypair is valid for the Service and trusted by its stored CA.
Otherwise it generates a new certificate valid for ten years. There is no
scheduled renewal. To rotate early, plan for a controller and webhook outage:
stop all replicas, delete the Secret, then restore the previous replica count
(two in the default install).

```console
kubectl -n kube-system scale deployment/local-volume-csi-controller --replicas=0
kubectl -n kube-system delete secret local-volume-csi-webhook-cert
kubectl -n kube-system scale deployment/local-volume-csi-controller --replicas=2
```

### cert-manager

If cert-manager is already installed in the cluster, it can issue and renew
the certificate:

{{< tabs >}}
{{< tab name="Helm" >}}
```yaml
webhook:
  certManager:
    enabled: true
```
{{< /tab >}}
{{< tab name="kustomize" >}}
```yaml
# overlay/kustomization.yaml (add to the existing resources and patches)
resources:
  - ../deploy/kustomize/base
  - webhook-cert.yaml
patches:
  - target:
      kind: ValidatingWebhookConfiguration
      name: local-volume-csi
    patch: |
      - op: add
        path: /metadata/annotations
        value:
          cert-manager.io/inject-ca-from: kube-system/local-volume-csi-webhook
  - target:
      kind: Deployment
      name: local-volume-csi-controller
    patch: |
      - op: add
        path: /spec/template/spec/containers/0/args/-
        value: --webhook-cert-dir=/etc/webhook/certs
      - op: add
        path: /spec/template/spec/containers/0/volumeMounts/-
        value:
          name: webhook-certs
          mountPath: /etc/webhook/certs
          readOnly: true
      - op: add
        path: /spec/template/spec/volumes/-
        value:
          name: webhook-certs
          secret:
            secretName: local-volume-csi-webhook-cert
```

```yaml
# webhook-cert.yaml
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: local-volume-csi-webhook
  namespace: kube-system
spec:
  selfSigned: {}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: local-volume-csi-webhook
  namespace: kube-system
spec:
  secretName: local-volume-csi-webhook-cert
  duration: 8760h
  renewBefore: 720h
  issuerRef:
    name: local-volume-csi-webhook
    kind: Issuer
  dnsNames:
    - local-volume-csi-webhook.kube-system.svc
    - local-volume-csi-webhook.kube-system.svc.cluster.local
```
{{< /tab >}}
{{< /tabs >}}

The controller then mints nothing, reads the mounted certificate and
reloads it when it is renewed; cainjector owns the `caBundle`. A transient
`IssuerNotFound` on the `Certificate` right after install is expected and
resolves by itself.

### Switching between the two

**Switching on a live install is unsupported.** Both paths use the same
Secret. Turning cert-manager off does not invalidate its certificate; the
controller can keep serving it after renewal stops. For a planned switch,
stop the old certificate manager for this Secret and all controller replicas
before replacing the Secret. Verify controller readiness and the new CA
bundle before relying on admission again.
