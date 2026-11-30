# CC Team Helm Chart

Deploys the all-in-one `cc-team` image (gateway + admin + worker + review-worker
in one process). Multiple replicas are safe in **standard mode** because shared
state lives in PostgreSQL + Redis and generated artifacts live in object
storage.

## Quick start (standard HA mode)

```bash
helm upgrade --install cc-team deploy/helm \
  --namespace cc-team --create-namespace \
  --set image.repository=ghcr.io/example/cc-team \
  --set image.tag=0.1.0 \
  --set database.dsn='postgres://cc:cc@postgres:5432/cc?sslmode=disable' \
  --set redis.url='redis://redis:6379/0' \
  --set blob.driver=s3 \
  --set blob.s3.endpoint='http://minio:9000' \
  --set blob.s3.bucket=cc-team \
  --set blob.s3.accessKey=minioadmin \
  --set blob.s3.secretKey=minioadmin \
  --set adminPassword='change-me'
```

The chart renders `config.yaml` from `values.yaml` (`server.listen`,
`database`, `redis`, `state`, `blob`, `admin`), or uses `config:` verbatim when
you provide a full file, e.g.:

```bash
helm upgrade --install cc-team deploy/helm -f my-values.yaml
```

`my-values.yaml` may embed the complete config:

```yaml
config: |
  version: 1
  server:
    listen: ":6789"
  database:
    driver: postgres
    dsn: postgres://cc:cc@postgres:5432/cc?sslmode=disable
  redis:
    url: redis://redis:6379/0
  state:
    driver: redis
  blob:
    driver: s3
    s3: {endpoint: http://minio:9000, bucket: cc-team, ...}
```

For production secrets prefer `configFromSecret` (mount an existing Secret that
contains `config.yaml`) and pass no `config` value.

## Lite mode (single replica, SQLite + local fs)

```bash
helm upgrade --install cc-team-lite deploy/helm \
  --set replicaCount=1 \
  --set database.driver=sqlite \
  --set database.dsn=/var/lib/cc-team/data.db \
  --set state.driver=memory \
  --set blob.driver=fs \
  --set blob.fsDir=/var/lib/cc-team/blobs \
  --set persistence.enabled=true \
  --set persistence.size=10Gi \
  --set adminPassword='change-me'
```

## Probes and metrics

- `/health` liveness, `/readyz` readiness (DB ping), `/metrics` Prometheus.
- All three are served on the same port; expose it through `service` / `ingress`.
- `proxy.responseGzip` defaults to true — keep it enabled and terminate TLS at
  the ingress so downstream traffic is compressed.

## Advanced: split roles

The image can run as a single role by overriding the command, e.g.:

```yaml
command: ["/usr/local/bin/gateway"]
```

Build per-role Deployments if you need separate scaling for gateway, admin,
worker or review-worker. Standard HA with the all-in-one Deployment is already
supported and validated in `docs/LB-TEST.md`.
