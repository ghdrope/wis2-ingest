# wis2-ingest

A small service that downloads weather data from WIS2 (WMO Information System 2.0), the system national weather services use to share their observations, and stores it as files in a local directory.

WIS2 announces new data through MQTT notifications. `wis2-ingest` subscribes to the topics you choose, downloads the BUFR file (the standard format for weather observations) each notification points to, checks it really is BUFR, and saves it. It runs as a single binary or as a container, and comes with a Helm chart for Kubernetes.

## How it works

For every notification on a subscribed topic:

1. Picks the download links (`rel: canonical`, type `application/octet-stream`, `application/bufr` or `application/x-bufr`).
2. Downloads the file, with a 2 minute timeout, using the credentials of the matching [auth policy](#auth-policies) if there is one.
3. Checks the file has the BUFR start and end markers, so HTML error pages and other content are not stored.
4. Saves it to the output directory as `<hash>.bufr`, where the hash comes from the topic and the link.

A file already in the output directory is not downloaded again, and several replicas can share one output directory: a lock file makes sure only one of them downloads each file. Files are written to `pending_validation/` first and only moved to the output directory once they pass the check, so whatever reads that directory never sees a partial file.

Notifications are queued and processed by 8 download workers, so slow downloads (e.g. a global cache that does not answer) never block the connection to the broker. If the queue (10,000 notifications) is full, new notifications are dropped and counted as `queue_full`.

If the connection to the broker drops, the client reconnects and subscribes again on its own.

## Install

- **Binary:** from the [Releases](https://github.com/ghdrope/wis2-ingest/releases) page.
- **Container image:** `ghcr.io/ghdrope/wis2-ingest`
- **From source:** `make build` (the binary goes to `.bin/wis2-ingest`).

## Configuration

Everything is set through environment variables:

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `WIS2_MQTT_TOPIC` | yes | | Topics to subscribe to, separated by `;` (e.g. `origin/a/wis2/#`) |
| `WIS2_OUTPUT_DIRECTORY` | yes | | Directory where the files are stored (created if missing) |
| `WIS2_MQTT_HOST` | no | `globalbroker.meteo.fr` | MQTT broker (TLS, port 8883) |
| `WIS2_MQTT_USERNAME` | no | `everyone` | Broker username |
| `WIS2_MQTT_PASSWORD` | no | `everyone` | Broker password |
| `WIS2_AUTH_POLICIES_CONFIGMAP_PATH` | no | `/etc/wis2-ingest/auth-policies-configmap.yaml` | [Auth policies](#auth-policies) file |
| `PORT` | no | `8080` | Port for metrics and health checks |
| `DEBUG` | no | `false` | When `true`, the liveness check always passes, to debug without a broker |

The default `everyone` / `everyone` credentials are the public ones shared across WIS2 for open data. They don't give access to restricted data.

## Usage

```bash
export WIS2_MQTT_TOPIC="origin/a/wis2/#"
export WIS2_OUTPUT_DIRECTORY="/tmp/wis2-ingest"

wis2-ingest validate     # check the configuration
wis2-ingest doctor       # check the configuration, the output directory and the broker connection
wis2-ingest ingestor     # start downloading
wis2-ingest version
```

`validate` and `doctor` accept `--verbose` to print the configuration (passwords are never printed).

## Auth policies

Some data needs credentials to download. An auth policy gives the username and password to use for the topics that match it (`+` and `#` wildcards are supported; the first match wins):

```yaml
authPolicies:
  - name: restricted-data
    topic: origin/a/wis2/example/data/restricted/#
    username: my-user
    password:
      value: my-password           # inline, for local testing
  - name: other-centre
    topic: origin/a/wis2/other/#
    username: my-user
    password:
      secretName: wis2-secrets     # read from /etc/wis2-ingest/wis2-secrets/other-centre
      secretKey: other-centre
```

If the file doesn't exist, files are downloaded without credentials.

For local runs, put the file at `hack/debug/auth-policies.yaml` (it is git-ignored), which is where the VS Code launch configuration looks for it.

## Monitoring

The HTTP server on `PORT` exposes:

- `/metrics`: Prometheus metrics:

  | Metric | Labels | What it counts |
  | --- | --- | --- |
  | `wis2_ingest_messages_received_total` | `topic` | Notifications received, before processing |
  | `wis2_ingest_files_success_total` | `topic` | Files stored |
  | `wis2_ingest_files_failed_total` | `topic`, `reason` | Files not stored: `invalid_message`, `request`, `auth_secret`, `download`, `auth` (HTTP 401/403), `http_status`, `invalid_bufr`, `storage`, `queue_full` (download queue full, notification dropped) |
  | `wis2_ingest_files_skipped_total` | `topic`, `reason` | Links not downloaded: `duplicate` (already stored), `locked` (another replica is on it), `no_valid_link` (notification without a downloadable link) |
  | `wis2_ingest_latency_seconds` | `topic` | Histogram: time to download, validate and store one file |
  | `wis2_ingest_delay_seconds` | `topic` | Histogram: time from the notification's `pubtime` to the file being stored |
  | `wis2_ingest_last_success_timestamp_seconds` | | Unix time of the last file stored; absent until the first one |
  | `wis2_ingest_mqtt_connected` | | 1 while connected and subscribed to every topic |
  | `wis2_ingest_mqtt_connection_lost_total` | | Connections to the broker lost |
  | `wis2_ingest_subscribed` | `topic` | 1 for each configured topic (as written in the configuration, wildcards included); alerts on stale topics can join on it to ignore topics removed on purpose |

- `/ready`: OK while the client is connected and subscribed to every topic.
- `/live`: fails only after the client has been disconnected for 5 minutes, so short broker outages don't restart the pod.

`hack/debug/` has a Docker Compose setup with Prometheus and a Grafana dashboard for these metrics.

## Kubernetes

```bash
helm install wis2-ingest ./charts
```

The main settings in `values.yaml`:

```yaml
ingestor:
  env:
    WIS2_MQTT_TOPIC:
      - origin/a/wis2/#
    WIS2_OUTPUT_DIRECTORY: /data

  volume:                          # where the files are stored
    enabled: true
    nfsMounts:
      nfs.example.com:             # NFS server
        /exports/wis2:             # path on the server
          - /data                  # mount path in the container

  authPolicies:
    enabled: true
    policies:
      - name: restricted-data
        topic: origin/a/wis2/example/data/restricted/#
        username: my-user
        password:
          secretKey: restricted-data
```

With auth policies, the passwords come from a Kubernetes Secret (`wis2-ingest-auth-policies-secrets` by default, set by `global.authPolicies.secretName`), with one key per policy:

```bash
kubectl create secret generic wis2-ingest-auth-policies-secrets \
  --from-literal=restricted-data='my-password'
```

## License

[MIT](LICENSE)
