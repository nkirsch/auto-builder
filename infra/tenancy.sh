#!/usr/bin/env bash
# Idempotent GCP + GitHub setup for multi-tenant mode (TENANCY.md): the hub
# service, the shared runner and provision jobs, their accounts and secrets,
# Workload Identity for app repos and the platform repo, the tick, and the
# apex domain. Safe to re-run. Defaults are extreme.org's. Personal settings
# (admin, other hubs, Claude IDs, home host) aren't in code: pass them on the
# first run; later runs read them back from the hub service, runner job and
# secret $NAME-HOME_HOST.
set -euo pipefail

PROJECT=${PROJECT:-nkirsch-auto-builder}
REGION=${REGION:-us-central1}
NAME=${NAME:-extreme}                  # prefixes every platform resource and secret
DOMAIN=${DOMAIN:-extreme.org}          # hub at the apex, apps on <slug>.$DOMAIN
SIGNAL_URL=${SIGNAL_URL:-https://signal.nick.org} # admin pushes (internal/notify); the server account must be in signal's SIGNAL_GOOGLE
ZONE=${ZONE:-extreme-org}              # Cloud DNS zone for $DOMAIN
HUB_ALIASES=${HUB_ALIASES-iterate.$DOMAIN}  # space-separated hosts in $DOMAIN that 308 to the hub
VISITORS_HOST=visitors.$DOMAIN         # mapped to the hub, which sends it to /visitors
AUTH_HOST=auth.$DOMAIN                 # mapped to the hub: the apps' sign-in issuer (TENANCY.md "App sign-in")
ORG=${ORG:-extreme-dot-org}            # GitHub org holding the app repos
PLATFORM_REPO=${PLATFORM_REPO:-extreme-dot-org/extreme}
# The hub service sits by its database; jobs, images and apps stay in $REGION.
HUB_REGION=${HUB_REGION:-us-west1}
# Shared instance: one database + role per hub, each role unprivileged.
SQL_PROJECT=${SQL_PROJECT:-nick-org-2019}
SQL_REGION=${SQL_REGION:-us-west1}
SQL_INSTANCE=${SQL_INSTANCE:-nick-org}
SQL_CONN=$SQL_PROJECT:$SQL_REGION:$SQL_INSTANCE
SQL_NAME=${NAME//-/_} # Postgres identifiers: no hyphens
ADMIN_LOGIN=${ADMIN_LOGIN-}              # first platform admin; only read when creating the hub service
ADMIN_EMAIL=${ADMIN_EMAIL-}
# Standalone boards on the hub's Apps page (platform admins) (space-separated name=board URL);
# each mounts the shared STATS_TOKEN secret, which this project holds.
SITES=${SITES-builder=https://builder.extreme.org}
# Other hubs on /admin/hubs (space-separated name=hub URL), each holding STATS_TOKEN; empty leaves the service's as is.
HUBS=${HUBS-}
# Names in SITES whose members may each create one app.
CREATORS_FROM=${CREATORS_FROM-builder}
# Claude auth for the runner: the comma-separated ANTHROPIC_* IDs of a
# Workload Identity Federation rule; the job gets them as env and no API key.
# Empty keeps the runner job's; with none there either, the job mounts ANTHROPIC_API_KEY.
CLAUDE_FEDERATION=${CLAUDE_FEDERATION-}
# A DNS name (dynamic DNS) whose IPs' visits /logs and /visitors leave out,
# kept in secret $NAME-HOME_HOST; empty keeps the secret's value.
HOME_HOST=${HOME_HOST-}
# The secret this hub's STATS_TOKEN comes from. Give a hub its own when hubs
# share a project but shouldn't read each other's /api/overview and /api/signins.
STATS_SECRET=${STATS_SECRET:-STATS_TOKEN}
# Spend reporting (TENANCY.md). A hub reporting up: the parent's URL and this
# hub's token, kept in secret $NAME-SPEND_REPORT_TOKEN. A parent: the name=token
# list, kept in secret $NAME-SPEND_REPORTERS, and SPEND_PUBLIC=on to show the
# total. Empty keeps the service's or the secret's.
SPEND_REPORT_TO=${SPEND_REPORT_TO-}
SPEND_REPORT_TOKEN=${SPEND_REPORT_TOKEN-}
SPEND_REPORTERS=${SPEND_REPORTERS-}
SPEND_PUBLIC=${SPEND_PUBLIC-}
# Billing (TENANCY.md "Billing"): BILLING=on and the Cloud Billing export
# table (project.dataset.gcp_billing_export_v1_*). Resources are labelled
# $NAME=<slug>, the runner job $NAME=_runner. Stripe keys, kept in secrets
# $NAME-STRIPE_SECRET_KEY and $NAME-STRIPE_WEBHOOK_SECRET. Empty keeps the
# service's or the secret's.
BILLING=${BILLING-}
BILLING_TABLE=${BILLING_TABLE-}
STRIPE_SECRET_KEY=${STRIPE_SECRET_KEY-}
STRIPE_WEBHOOK_SECRET=${STRIPE_WEBHOOK_SECRET-}

g() { gcloud --project "$PROJECT" --quiet "$@"; }
gs() { gcloud --project "$SQL_PROJECT" --quiet "$@"; }
run_env() { # services|jobs NAME PREFIX: NAME's plain env vars starting with PREFIX, as A=1,B=2
  local region=$REGION; [ "$1" = services ] && region=$HUB_REGION
  g run "$1" describe "$2" --region "$region" --format json 2>/dev/null | python3 -c '
import json, sys
try:
    spec = json.load(sys.stdin)["spec"]["template"]["spec"]
except ValueError:
    sys.exit()
spec = spec.get("template", {}).get("spec", spec)  # a job nests one more template
print(",".join("%s=%s" % (e["name"], e["value"]) for c in spec.get("containers", [])
    for e in c.get("env", []) if e["name"].startswith(sys.argv[1]) and "value" in e))' "$3"
}
CLAUDE_FEDERATION=${CLAUDE_FEDERATION:-$(run_env jobs "$NAME-runner" ANTHROPIC_)}
KEY_SECRET=$([ -n "$CLAUDE_FEDERATION" ] || echo ANTHROPIC_API_KEY)
log() { echo "== $*"; }
retry() { for _ in 1 2 3 4 5 6; do "$@" && return; sleep 10; done; return 1; }
sa() { echo "$NAME-$1@$PROJECT.iam.gserviceaccount.com"; }
NUMBER=$(gcloud projects describe "$PROJECT" --format 'value(projectNumber)')

log "apis"
g services enable run.googleapis.com sqladmin.googleapis.com artifactregistry.googleapis.com \
  secretmanager.googleapis.com cloudscheduler.googleapis.com iamcredentials.googleapis.com \
  sts.googleapis.com dns.googleapis.com storage.googleapis.com cloudresourcemanager.googleapis.com \
  gmail.googleapis.com

secret() { # name value: create once; later runs keep the value
  g secrets describe "$1" >/dev/null 2>&1 ||
    printf '%s' "$2" | g secrets create "$1" --replication-policy automatic --data-file -
}

log "database $SQL_NAME on $SQL_CONN"
gs sql instances describe "$SQL_INSTANCE" >/dev/null 2>&1 || { echo "no instance $SQL_CONN" >&2; exit 1; }
# sql STATEMENTS — run as postgres through cloud-sql-proxy (brew install cloud-sql-proxy).
# The postgres password is reset to a throwaway value each time.
sql() {
  local port=54329 pw
  pw=$(openssl rand -hex 24)
  gs sql users set-password postgres --instance "$SQL_INSTANCE" --password "$pw" >/dev/null
  cloud-sql-proxy --gcloud-auth --port "$port" "$SQL_CONN" >/dev/null 2>&1 &
  local proxy=$!
  for _ in $(seq 30); do pg_isready -q -h 127.0.0.1 -p "$port" && break; sleep 1; done
  local rc=0
  PGPASSWORD=$pw psql -q -v ON_ERROR_STOP=1 -h 127.0.0.1 -p "$port" -U postgres -d postgres -c "$1" || rc=$?
  kill "$proxy"
  return $rc
}
# Role and database are made in SQL, not gcloud: gcloud users join cloudsqlsuperuser,
# which owns every gcloud-made database, so apps could read each other's data.
if ! g secrets describe "$NAME-DATABASE_URL" >/dev/null 2>&1; then
  pw=$(openssl rand -hex 24)
  sql "DO \$\$BEGIN
         IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$SQL_NAME') THEN CREATE ROLE $SQL_NAME LOGIN; END IF;
       END\$\$;
       ALTER ROLE $SQL_NAME PASSWORD '$pw';"
  secret "$NAME-DATABASE_URL" "postgres://$SQL_NAME:$pw@/$SQL_NAME?host=/cloudsql/$SQL_CONN"
fi
# postgres administers the role but needs SET to hand it a database.
sql "GRANT $SQL_NAME TO postgres WITH INHERIT FALSE, SET TRUE"
gs sql databases describe "$SQL_NAME" --instance "$SQL_INSTANCE" >/dev/null 2>&1 ||
  sql "CREATE DATABASE $SQL_NAME OWNER $SQL_NAME"
# Only the owner can revoke PUBLIC's CONNECT; from postgres, REVOKE does nothing.
sql "SET ROLE $SQL_NAME;
     REVOKE ALL ON DATABASE $SQL_NAME FROM PUBLIC;
     GRANT CONNECT ON DATABASE $SQL_NAME TO postgres"

log "secrets"
secret "$NAME-SESSION_KEY" "$(openssl rand -hex 32)"
secret "$NAME-TICK_TOKEN" "$(openssl rand -hex 32)"
secret "$NAME-ADMIN_TOKEN" "$(openssl rand -hex 32)" # the tenant API, and cmd/hub
secret "$STATS_SECRET" "$(openssl rand -hex 32)" # STATS_TOKEN: shared with bootstrap.sh and the single-board sites
# Filled in by hand (TENANCY.md manual steps).
for s in GITHUB_CLIENT_ID GITHUB_CLIENT_SECRET GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET \
  APPLE_CLIENT_ID APPLE_TEAM_ID APPLE_KEY_ID APPLE_PRIVATE_KEY GH_APP_ID GH_APP_INSTALLATION_ID GH_APP_PRIVATE_KEY $KEY_SECRET; do
  secret "$NAME-$s" unset
done
# mounts "ENV=SECRET ..." → ENV=SECRET:latest,...
mounts() { for m in $1; do printf '%s:latest,' "$m"; done | sed 's/,$//'; }
prefixed() { for s in $1; do printf '%s=%s ' "$s" "$NAME-$s"; done; }
APP_SECRETS="GH_APP_ID GH_APP_INSTALLATION_ID GH_APP_PRIVATE_KEY"
APPLE_SECRETS="APPLE_CLIENT_ID APPLE_TEAM_ID APPLE_KEY_ID APPLE_PRIVATE_KEY"
SERVER_MOUNTS="$(prefixed "DATABASE_URL SESSION_KEY TICK_TOKEN ADMIN_TOKEN GITHUB_CLIENT_ID GITHUB_CLIENT_SECRET GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET $APPLE_SECRETS $APP_SECRETS") STATS_TOKEN=$STATS_SECRET"
RUNNER_MOUNTS=$(prefixed "$KEY_SECRET")
if [ -n "$HOME_HOST" ]; then
  if ! g secrets describe "$NAME-HOME_HOST" >/dev/null 2>&1; then
    secret "$NAME-HOME_HOST" "$HOME_HOST"
  elif [ "$(g secrets versions access latest --secret "$NAME-HOME_HOST")" != "$HOME_HOST" ]; then
    printf '%s' "$HOME_HOST" | g secrets versions add "$NAME-HOME_HOST" --data-file - >/dev/null
  fi
fi
HOME_MOUNT=$(g secrets describe "$NAME-HOME_HOST" >/dev/null 2>&1 && echo "HOME_HOST=$NAME-HOME_HOST" || true)
SERVER_MOUNTS="$SERVER_MOUNTS $HOME_MOUNT"
SPEND_MOUNTS=""
for s in SPEND_REPORT_TOKEN SPEND_REPORTERS STRIPE_SECRET_KEY STRIPE_WEBHOOK_SECRET; do
  if [ -n "${!s}" ]; then
    if ! g secrets describe "$NAME-$s" >/dev/null 2>&1; then
      secret "$NAME-$s" "${!s}"
    elif [ "$(g secrets versions access latest --secret "$NAME-$s")" != "${!s}" ]; then
      printf '%s' "${!s}" | g secrets versions add "$NAME-$s" --data-file - >/dev/null
    fi
  fi
  if g secrets describe "$NAME-$s" >/dev/null 2>&1; then SPEND_MOUNTS="$SPEND_MOUNTS $s=$NAME-$s"; fi
done
SERVER_MOUNTS="$SERVER_MOUNTS $SPEND_MOUNTS"
PROVISION_MOUNTS="$(prefixed "DATABASE_URL $APP_SECRETS")"

log "artifact registry $NAME, bucket $PROJECT-$NAME"
g artifacts repositories describe "$NAME" --location "$REGION" >/dev/null 2>&1 ||
  g artifacts repositories create "$NAME" --location "$REGION" --repository-format docker
gcloud storage buckets describe "gs://$PROJECT-$NAME" >/dev/null 2>&1 ||
  gcloud storage buckets create "gs://$PROJECT-$NAME" --project "$PROJECT" --location "$REGION" \
    --uniform-bucket-level-access --public-access-prevention

log "service accounts"
for a in server runner deployer provisioner; do
  g iam service-accounts describe "$(sa $a)" >/dev/null 2>&1 || g iam service-accounts create "$NAME-$a"
done
sql_client() { retry gs projects add-iam-policy-binding "$SQL_PROJECT" --member "serviceAccount:$(sa $1)" \
  --role roles/cloudsql.client --condition None >/dev/null; }
proj_role() { retry g projects add-iam-policy-binding "$PROJECT" --member "serviceAccount:$(sa $1)" \
  --role "$2" --condition None >/dev/null; }
secret_access() { # account "ENV=SECRET ..."
  for m in $2; do
    retry g secrets add-iam-policy-binding "${m#*=}" --member "serviceAccount:$(sa $1)" \
      --role roles/secretmanager.secretAccessor >/dev/null
  done
}
act_as() { # who whom
  retry g iam service-accounts add-iam-policy-binding "$(sa $2)" \
    --member "serviceAccount:$(sa $1)" --role roles/iam.serviceAccountUser >/dev/null
}
# The hub: its database and secrets, its bucket, starting both jobs (never changing them),
# reading the apps' services to mark merges shipped, and their request logs
# (each app's <slug>-requests view) for boards' /logs.
sql_client server
proj_role server roles/run.viewer
proj_role server roles/logging.viewAccessor
# The hub's own request log, for its 5xx alerts (each app's view comes from provisioning).
g logging views describe "$NAME-requests" --bucket _Default --location global >/dev/null 2>&1 ||
  g logging views create "$NAME-requests" --bucket _Default --location global \
    --log-filter "resource.type=\"cloud_run_revision\" AND resource.labels.service_name=\"$NAME\" AND LOG_ID(\"run.googleapis.com/requests\")"
secret_access server "$SERVER_MOUNTS"
retry gcloud storage buckets add-iam-policy-binding "gs://$PROJECT-$NAME" \
  --member "serviceAccount:$(sa server)" --role roles/storage.objectUser >/dev/null
act_as server runner
# Starting the provision job needs no actAs; the hub must not be able to run anything as the provisioner.
g iam service-accounts remove-iam-policy-binding "$(sa provisioner)" \
  --member "serviceAccount:$(sa server)" --role roles/iam.serviceAccountUser >/dev/null 2>&1 || true
# The runner runs the agent on untrusted text: only the Anthropic key.
secret_access runner "$RUNNER_MOUNTS"
# The provisioner creates each app's resources; the internet-facing hub never
# holds these roles.
for r in roles/run.admin roles/iam.serviceAccountAdmin roles/iam.serviceAccountUser \
  roles/artifactregistry.admin roles/dns.admin roles/logging.configWriter; do
  proj_role provisioner "$r"
done
sql_client provisioner
secret_access provisioner "$PROVISION_MOUNTS"
# Deploys update the existing service and jobs as their accounts.
retry g artifacts repositories add-iam-policy-binding "$NAME" --location "$REGION" \
  --member "serviceAccount:$(sa deployer)" --role roles/artifactregistry.writer >/dev/null
for a in server runner provisioner; do act_as deployer "$a"; done

log "workload identity pool $NAME"
g iam workload-identity-pools describe "$NAME" --location global >/dev/null 2>&1 ||
  g iam workload-identity-pools create "$NAME" --location global --display-name "$NAME"
provider() { # id condition: only master may deploy; the agent pushes branches
  if g iam workload-identity-pools providers describe "$1" --location global --workload-identity-pool "$NAME" >/dev/null 2>&1; then
    g iam workload-identity-pools providers update-oidc "$1" --location global \
      --workload-identity-pool "$NAME" --attribute-condition "$2" >/dev/null
  else
    g iam workload-identity-pools providers create-oidc "$1" --location global \
      --workload-identity-pool "$NAME" --issuer-uri https://token.actions.githubusercontent.com \
      --attribute-mapping 'google.subject=assertion.sub,attribute.repository=assertion.repository,attribute.ref=assertion.ref' \
      --attribute-condition "$2"
  fi
}
# App repos (the provisioner binds each app's deployer to its own repo).
provider github "assertion.repository_owner == '$ORG' && assertion.ref == 'refs/heads/master'"
# The platform repo deploys the hub and jobs: from master, or a v* release
# (DEPLOY_ON=release; deploy.yml refuses a tag not on master).
provider platform "assertion.repository == '$PLATFORM_REPO' && (assertion.ref == 'refs/heads/master' || assertion.ref.startsWith('refs/tags/v'))"
retry g iam service-accounts add-iam-policy-binding "$(sa deployer)" --role roles/iam.workloadIdentityUser \
  --member "principalSet://iam.googleapis.com/projects/$NUMBER/locations/global/workloadIdentityPools/$NAME/attribute.repository/$PLATFORM_REPO" >/dev/null

# Placeholders until the platform repo's deploy pushes real images; deploys
# change only the image and a few env vars, so this config persists.
log "cloud run service $NAME"
if ! g run services describe "$NAME" --region "$HUB_REGION" >/dev/null 2>&1; then
  : "${ADMIN_LOGIN:?creating the hub: set ADMIN_LOGIN (and ADMIN_EMAIL)}"
  g run deploy "$NAME" --region "$HUB_REGION" --image us-docker.pkg.dev/cloudrun/container/hello \
    --service-account "$(sa server)" --allow-unauthenticated \
    --add-cloudsql-instances "$SQL_CONN" \
    --set-env-vars "TENANCY=on,SIGNAL_URL=$SIGNAL_URL,REPO=$PLATFORM_REPO,TENANT_ORG=$ORG,BASE_URL=https://$DOMAIN,GCS_BUCKET=$PROJECT-$NAME,GCP_PROJECT=$PROJECT,GCP_REGION=$REGION,RUNNER_JOB=$NAME-runner,PROVISION_JOB=$NAME-provision,ADMIN_LOGIN=$ADMIN_LOGIN,ADMIN_EMAIL=$ADMIN_EMAIL,ISSUE_SYNC=on" \
    --set-secrets "$(mounts "$SERVER_MOUNTS")" \
    --min-instances 0 --max-instances 2 --memory 512Mi
fi
# Hubs created before the all-sites page and aliases lack these; ^;^ keeps SITES' spaces and REDIRECT_HOSTS' commas.
aliases=$(echo $HUB_ALIASES | tr ' ' ,)
g run services update "$NAME" --region "$HUB_REGION" \
  --update-env-vars "^;^SITES=$SITES;CREATORS_FROM=$CREATORS_FROM;APP_DOMAIN=$DOMAIN;REDIRECT_HOSTS=$aliases${HUBS:+;HUBS=$HUBS}${SPEND_REPORT_TO:+;SPEND_REPORT_TO=$SPEND_REPORT_TO}${SPEND_PUBLIC:+;SPEND_PUBLIC=$SPEND_PUBLIC}${BILLING:+;BILLING=$BILLING}${BILLING_TABLE:+;BILLING_TABLE=$BILLING_TABLE;BILLING_LABEL=$NAME}" \
  --update-secrets "$(mounts "STATS_TOKEN=$STATS_SECRET $(prefixed "$APPLE_SECRETS")$HOME_MOUNT $SPEND_MOUNTS")" >/dev/null
if [ -n "$BILLING_TABLE" ]; then
  # The hub queries the billing export, which lives in the billing account's project.
  bill_project=${BILLING_TABLE%%.*} rest=${BILLING_TABLE#*.}
  gcloud projects add-iam-policy-binding "$bill_project" --quiet --condition None \
    --member "serviceAccount:$(sa server)" --role roles/bigquery.jobUser >/dev/null
  # Dataset IAM bindings (bq add-iam-policy-binding) need allowlisting; add a READER to its ACL.
  ds="$bill_project:${rest%%.*}" acl=$(mktemp)
  bq show --format=json "$ds" | python3 -c '
import json, sys
sa = sys.argv[1]
acc = json.load(sys.stdin).get("access", [])
if not any(a.get("userByEmail") == sa for a in acc):
    acc.append({"role": "READER", "userByEmail": sa})
json.dump({"access": acc}, sys.stdout)' "$(sa server)" >"$acl"
  bq update --source "$acl" "$ds" >/dev/null
  rm -f "$acl"
fi
retry g run services add-iam-policy-binding "$NAME" --region "$HUB_REGION" \
  --member "serviceAccount:$(sa deployer)" --role roles/run.developer >/dev/null

log "jobs $NAME-runner, $NAME-provision"
if ! g run jobs describe "$NAME-runner" --region "$REGION" >/dev/null 2>&1; then
  g run jobs create "$NAME-runner" --region "$REGION" --image us-docker.pkg.dev/cloudrun/container/job:latest \
    --service-account "$(sa runner)" --task-timeout 60m --max-retries 0 --cpu 2 --memory 4Gi \
    --set-env-vars "BASE_URL=https://$DOMAIN${CLAUDE_FEDERATION:+,$CLAUDE_FEDERATION}" \
    ${RUNNER_MOUNTS:+--set-secrets "$(mounts "$RUNNER_MOUNTS")"}
fi
if [ -n "$CLAUDE_FEDERATION" ]; then
  g run jobs update "$NAME-runner" --region "$REGION" --update-env-vars "$CLAUDE_FEDERATION" \
    --remove-secrets ANTHROPIC_API_KEY >/dev/null
fi
if ! g run jobs describe "$NAME-provision" --region "$REGION" >/dev/null 2>&1; then
  g run jobs create "$NAME-provision" --region "$REGION" --image us-docker.pkg.dev/cloudrun/container/job:latest \
    --service-account "$(sa provisioner)" --task-timeout 30m --max-retries 0 \
    --set-cloudsql-instances "$SQL_CONN" \
    --set-env-vars "GCP_PROJECT=$PROJECT,GCP_REGION=$REGION,TENANT_ORG=$ORG,APP_DOMAIN=$DOMAIN,DNS_ZONE=$ZONE,WIF_POOL=$NAME,WIF_PROVIDER=github,PLATFORM_REPO=$PLATFORM_REPO,UPSTREAM=${UPSTREAM:-nkirsch/auto-builder}" \
    --set-secrets "$(mounts "$PROVISION_MOUNTS")"
fi
# Billing attributes the runner's cost by this label and each app's by $NAME=<slug>.
g run jobs update "$NAME-runner" --region "$REGION" --update-labels "$NAME=_runner" >/dev/null
g run jobs update "$NAME-provision" --region "$REGION" --update-env-vars "BILLING_LABEL=$NAME" >/dev/null
job_role() { # job account role
  retry g run jobs add-iam-policy-binding "$NAME-$1" --region "$REGION" \
    --member "serviceAccount:$(sa $2)" --role "$3" >/dev/null
}
# The hub starts the runner with env overrides (RUN_ID, RUN_TOKEN, TENANT) and
# cancels its executions. It only starts the provision job, which reads its
# work from the control database: no overrides, so the hub can't point the
# provisioner's roles at anything. It can update neither job.
job_role runner server roles/run.jobsExecutorWithOverrides
job_role provision server roles/run.invoker
for j in runner provision; do
  g run jobs remove-iam-policy-binding "$NAME-$j" --region "$REGION" \
    --member "serviceAccount:$(sa server)" --role roles/run.developer >/dev/null 2>&1 || true
  # Deploys update their images.
  job_role "$j" deployer roles/run.developer
done

log "scheduler tick"
if ! g scheduler jobs describe "$NAME-tick" --location "$REGION" >/dev/null 2>&1; then
  tick=$(g secrets versions access latest --secret "$NAME-TICK_TOKEN")
  g scheduler jobs create http "$NAME-tick" --location "$REGION" --schedule '*/10 * * * *' \
    --uri "https://$DOMAIN/api/gate/tick" --http-method POST --headers "Authorization=Bearer $tick"
fi

log "domain $DOMAIN"
g beta run domain-mappings describe --domain "$DOMAIN" --region "$HUB_REGION" >/dev/null 2>&1 ||
  g beta run domain-mappings create --service "$NAME" --domain "$DOMAIN" --region "$HUB_REGION"
# The apex can't be a CNAME: copy the mapping's A/AAAA records into the zone.
for type in A AAAA; do
  rr=$(g beta run domain-mappings describe --domain "$DOMAIN" --region "$HUB_REGION" \
    --format json | jq -r --arg t "$type" '[.status.resourceRecords[]? | select(.type == $t) | .rrdata] | join(",")')
  [ -n "$rr" ] || continue
  g dns record-sets describe "$DOMAIN." --type "$type" --zone "$ZONE" >/dev/null 2>&1 ||
    g dns record-sets create "$DOMAIN." --type "$type" --ttl 300 --rrdatas "$rr" --zone "$ZONE"
done

for host in $HUB_ALIASES $VISITORS_HOST $AUTH_HOST; do
  log "alias $host"
  g beta run domain-mappings describe --domain "$host" --region "$HUB_REGION" >/dev/null 2>&1 ||
    g beta run domain-mappings create --service "$NAME" --domain "$host" --region "$HUB_REGION"
  g dns record-sets describe "$host." --type CNAME --zone "$ZONE" >/dev/null 2>&1 ||
    g dns record-sets create "$host." --type CNAME --ttl 300 --rrdatas ghs.googlehosted.com. --zone "$ZONE"
done

log "github: $PLATFORM_REPO deploy variables"
if gh auth status >/dev/null 2>&1; then
  set_var() { gh variable set "$1" -R "$PLATFORM_REPO" --body "$2" >/dev/null; }
  set_var GCP_PROJECT "$PROJECT"
  set_var GCP_REGION "$REGION"
  set_var HUB_REGION "$HUB_REGION"
  set_var GCP_WIF_PROVIDER "projects/$NUMBER/locations/global/workloadIdentityPools/$NAME/providers/platform"
  set_var GCP_DEPLOYER "$(sa deployer)"
  set_var IMAGE "$REGION-docker.pkg.dev/$PROJECT/$NAME"
  set_var SERVICE "$NAME"
  set_var JOB "$NAME-runner"
  set_var PROVISION_JOB "$NAME-provision"
else
  echo "!! gh not signed in: set $PLATFORM_REPO's deploy variables by hand"
fi
log "done; set DEPLOY_ON=push in $PLATFORM_REPO's app.env to deploy the hub"
