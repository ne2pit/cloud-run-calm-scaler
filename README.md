# cloud-run-calm-scaler

A small, stateless Cloud Run Job that **calmly** scales Cloud Run services running in
[manual scaling mode](https://cloud.google.com/run/docs/configuring/services/manual-scaling).
Triggered by Cloud Scheduler, it reads CPU utilization percentiles from Cloud Monitoring and
moves each service's instance count toward a target, a few instances at a time.

Use it when Cloud Run's built-in autoscaler reacts too eagerly for your workload: you want
predictable instance counts, hard min/max bounds, and step limits on how fast capacity changes.

```
scaler --project my-proj --region europe-west1 \
  api --p50 60 --min 2 --max 5 --max-step 1 \
  --service worker --p95 90 --max 10 --max-step-up 1 --max-step-down 5
```

## How it decides

For each service, on every run:

1. Read the current manual instance count. If it is outside `[min, max]`, set it to the nearest
   bound and stop (no metrics needed).
2. Read the CPU utilization distribution of all the service's instances over `--window` (one
   Cloud Monitoring call per service) and compute each requested percentile from it.
3. Every target asks for `ceil(current × observed / target)` instances. The **highest** wins:
   any target can scale up, but scaling down needs every target to agree.
4. Limit the change to `--max-step-up` / `--max-step-down`, then clamp to `[min, max]`.
5. Patch only `scaling.manualInstanceCount` (unless `--dry-run`).

Each run logs one structured `scale decision` line per service with all inputs and the reason.

## Command line

```
scaler [GLOBAL OPTIONS] [DEFAULT SERVICE OPTIONS] [--service] NAME [SERVICE OPTIONS] [--service NAME [SERVICE OPTIONS]]...
```

- The first word that is not an option starts the first service; `--service NAME` starts each
  following one.
- **Service options before the first service are defaults** for every service. Options after a
  service name apply only to that service and override the defaults.
- A service that sets any `--pNN` uses only its own targets (targets are not merged with defaults).
- A more specific option wins: `--max-step-up` / `--max-step-down` override `--max-step`.
- Global options may appear anywhere. Repeating an option within one service is an error.
- Both `--opt value` and `--opt=value` work. Boolean options take no value (`--dry-run`) or
  `--dry-run=false`.

| Global option    | Env fallback | Description |
|------------------|--------------|-------------|
| `--project`      | `PROJECT_ID` | GCP project ID (required) |
| `--region`       | `REGION`     | Region of the target services (required) |
| `--dry-run`      | `DRY_RUN`    | Log decisions, do not change services |
| `--log-level`    | `LOG_LEVEL`  | `debug`, `info` (default), `warn`, `error` |
| `--print-config` |              | Print the effective per-service configuration as JSON and exit |
| `--version`      |              | Print version and exit |

| Service option    | Default    | Description |
|-------------------|------------|-------------|
| `--pNN PERCENT`   | —          | Keep the NN-th percentile (1–99) of CPU utilization at PERCENT (integer 1–100). Repeatable with different NN. At least one is required. |
| `--min N`         | `1`        | Minimum instances (scale to zero is not supported yet) |
| `--max N`         | —          | Maximum instances (required) |
| `--max-step N`    |            | Sets both step limits |
| `--max-step-up N` | `2`        | Max instances added per run |
| `--max-step-down N` | `1`      | Max instances removed per run |
| `--window D`      | `5m`       | Metric window (Go duration, ≥ `1m`). Use at least the schedule interval. |

If no arguments are given, the whole command line is read from the `SCALER_ARGS` environment
variable (split on whitespace).

Example with shared defaults:

```
scaler --project p --region r --min 2 --max-step 1 --p95 80 \
  api --max 10 \
  --service worker --max 5 --p50 60 --max-step-down 3
```

`api` scales on p95 ≤ 80% within 2–10 instances, ±1 per run. `worker` scales on p50 ≤ 60%
(its own target replaces the default p95) within 2–5, +1/−3 per run. Check with `--print-config`.

### About CPU percentiles

`run.googleapis.com/container/cpu/utilizations` is a distribution of per-instance CPU samples.
The scaler sums the bucket counts across all instances and revisions in the window and
interpolates the percentile inside the matching bucket, so any percentile 1–99 is available
from a single API call. Accuracy is limited by the bucket width of the metric.

## Container image

Images are published to GitHub Container Registry for `linux/amd64` and `linux/arm64`, signed
with cosign (keyless) and shipped with SBOM and provenance attestations:

```
ghcr.io/ne2pit/cloud-run-calm-scaler:<version>   # e.g. 0.1.0, 0.1
ghcr.io/ne2pit/cloud-run-calm-scaler:edge        # latest main
```

Cloud Run cannot pull from `ghcr.io` directly. Use either:

**A. An Artifact Registry remote repository that proxies GHCR** (recommended, stays up to date):

```bash
gcloud artifacts repositories create ghcr \
  --project=$PROJECT --location=$REGION --repository-format=docker \
  --mode=remote-repository --remote-docker-repo=https://ghcr.io
IMAGE=$REGION-docker.pkg.dev/$PROJECT/ghcr/ne2pit/cloud-run-calm-scaler:0.1.0
```

**B. A copy into your own Artifact Registry repository:**

```bash
docker pull ghcr.io/ne2pit/cloud-run-calm-scaler:0.1.0
docker tag  ghcr.io/ne2pit/cloud-run-calm-scaler:0.1.0 $REGION-docker.pkg.dev/$PROJECT/$REPO/cloud-run-calm-scaler:0.1.0
docker push $REGION-docker.pkg.dev/$PROJECT/$REPO/cloud-run-calm-scaler:0.1.0
```

Verify a signature:

```bash
cosign verify ghcr.io/ne2pit/cloud-run-calm-scaler:0.1.0 \
  --certificate-identity-regexp='^https://github.com/ne2pit/cloud-run-calm-scaler/' \
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com
```

## Deploying on Google Cloud

```bash
PROJECT=my-project
REGION=europe-west1
TARGETS="api worker"                    # services to control
SA=calm-scaler@$PROJECT.iam.gserviceaccount.com
```

### 0. Evaluate first (optional)

`--dry-run` also works on services still in automatic scaling mode: it uses the service's
observed instance count (`run.googleapis.com/container/instance_count`) instead of the manual
count, so you can see what the scaler would do before handing control over:

```bash
go run ./cmd/scaler --project=$PROJECT --region=$REGION --dry-run my-api --p95 70 --max 10
```

Only `roles/run.viewer` and `roles/monitoring.viewer` are needed for this.

### 1. Switch target services to manual scaling

```bash
for SVC in $TARGETS; do
  gcloud run services update $SVC --region=$REGION --scaling=2   # initial instance count
done
```

From now on Cloud Run's autoscaler is off for these services; the scaler owns the count.

### 2. Service account and permissions

```bash
gcloud iam service-accounts create calm-scaler --display-name="Cloud Run calm scaler"

# Read metrics
gcloud projects add-iam-policy-binding $PROJECT \
  --member=serviceAccount:$SA --role=roles/monitoring.viewer

for SVC in $TARGETS; do
  # Read and update each target service
  gcloud run services add-iam-policy-binding $SVC --region=$REGION \
    --member=serviceAccount:$SA --role=roles/run.developer

  # Updating a service requires actAs on the service's own runtime identity
  RUNTIME_SA=$(gcloud run services describe $SVC --region=$REGION \
    --format='value(spec.template.spec.serviceAccountName)')
  gcloud iam service-accounts add-iam-policy-binding $RUNTIME_SA \
    --member=serviceAccount:$SA --role=roles/iam.serviceAccountUser
done
```

### 3. Create the job

Bake the configuration into the job (simplest; one schedule for all services):

```bash
gcloud run jobs create calm-scaler --region=$REGION \
  --image=$IMAGE --service-account=$SA \
  --max-retries=0 --task-timeout=120s \
  --args="--project=$PROJECT,--region=$REGION,api,--p50=60,--min=2,--max=5,--max-step=1,--service=worker,--p95=90,--max=10"
```

`--max-retries=0`: a failed run (e.g. missing metrics) is corrected by the next scheduled run;
retrying immediately could double-apply a step.

Try it once in dry-run mode:

```bash
gcloud run jobs execute calm-scaler --region=$REGION --wait \
  --args="--project=$PROJECT,--region=$REGION,--dry-run,api,--p50=60,--max=5"
```

### 4. Schedule it

```bash
gcloud iam service-accounts create calm-scaler-invoker
INVOKER=calm-scaler-invoker@$PROJECT.iam.gserviceaccount.com
gcloud run jobs add-iam-policy-binding calm-scaler --region=$REGION \
  --member=serviceAccount:$INVOKER --role=roles/run.invoker

gcloud scheduler jobs create http calm-scaler --location=$REGION \
  --schedule="*/5 * * * *" \
  --uri="https://run.googleapis.com/v2/projects/$PROJECT/locations/$REGION/jobs/calm-scaler:run" \
  --http-method=POST \
  --oauth-service-account-email=$INVOKER
```

**Different schedules per service:** keep the job generic and pass arguments per trigger with
`--message-body`. The invoker then needs `roles/run.jobsExecutorWithOverrides` instead of
`roles/run.invoker`:

```bash
gcloud scheduler jobs create http calm-scaler-worker --location=$REGION \
  --schedule="*/10 * * * *" \
  --uri="https://run.googleapis.com/v2/projects/$PROJECT/locations/$REGION/jobs/calm-scaler:run" \
  --http-method=POST --oauth-service-account-email=$INVOKER \
  --headers=Content-Type=application/json \
  --message-body='{"overrides":{"containerOverrides":[{"args":["--project='$PROJECT'","--region='$REGION'","worker","--p95=90","--max=10","--window=10m"]}]}}'
```

## Observability

Logs are JSON with Cloud Logging field names (`severity`, `message`). Useful filter:

```
resource.type="cloud_run_job"
resource.labels.job_name="calm-scaler"
jsonPayload.message="scale decision"
```

Fields: `service`, `current_instances`, `raw_desired`, `desired_instances`, `driver` (the
target that decided), `reason` (`proportional`, `capped-scale-up`, `capped-scale-down`,
`clamped-to-min`, `clamped-to-max`, `no-change`, `below-min`, `above-max`) and `signals`
(observed value, target and requested count per percentile).

Repeated `capped-scale-up` means the service is saturated and the step limit may be too
conservative. The process exits with code 1 if any service failed, so the job execution
shows as failed.

## Cost

Per service and run: one Cloud Monitoring read, one Cloud Run Admin API `GET`, and at most one
`PATCH` (Admin API calls are free). At a 5-minute schedule that is ~8,640 Monitoring reads per
service per month, which is within the free monthly allotment for most projects. The job itself
runs for a few seconds per execution.

## Limitations and roadmap

- Scale to zero is not supported (`--min` ≥ 1). Waking a service from zero needs a signal that
  exists while no instance is running, so it will be a separate policy.
- CPU is the only metric for now. The configuration and scaling logic already handle several
  targets per service; more metrics (request count, latency, memory) can be added the same way.
- No cooldown or dead band yet; the step limits and the schedule interval are the dampers.
- All services in one invocation must be in the same project and region.

## Development

```bash
go test -race ./...
go test ./internal/config -run='^$' -fuzz=FuzzParse -fuzztime=30s
gcloud auth application-default login
go run ./cmd/scaler --project=$PROJECT --region=$REGION --dry-run api --p50 60 --max 5
```

## License

Apache 2.0. See [LICENSE](LICENSE).
