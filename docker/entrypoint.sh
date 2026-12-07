#!/usr/bin/env bash

set -e

cd /ragflow

echo "Start RAGFlow $@, version: $(cat /ragflow/VERSION)"

render_service_conf() {
    local -A input_env=()
    local entry name
    while IFS= read -r -d '' entry; do
        name="${entry%%=*}"
        if [[ -n "$name" ]]; then
            input_env["$name"]="${entry#*=}"
        fi
    done

    # Expand environment placeholders without reinterpreting the YAML around them.
    local pattern='[$][{]([a-zA-Z_][a-zA-Z0-9_]*)(:-([^}]*))?[}]|[$]([a-zA-Z_][a-zA-Z0-9_]*)'
    local line rendered placeholder varname value
    while IFS= read -r line || [[ -n "$line" ]]; do
        rendered=""
        while [[ "$line" =~ $pattern ]]; do
            placeholder="${BASH_REMATCH[0]}"
            varname="${BASH_REMATCH[1]:-${BASH_REMATCH[4]}}"
            value="${input_env[$varname]}"
            rendered+="${line%%"$placeholder"*}${value:-${BASH_REMATCH[3]}}"
            line="${line#*"$placeholder"}"
        done
        printf '%s%s\n' "$rendered" "$line"
    done < "$1"
}

# Capture the environment before the renderer creates any temporary variables.
rm -f conf/service_conf.yaml
render_service_conf conf/service_conf.yaml.template < <(command env -0) > conf/service_conf.yaml

export LD_LIBRARY_PATH="/usr/lib/x86_64-linux-gnu/"

# -----------------------------------------------------------------------------
# Legacy launcher flags. Deployments written for the multi-process entrypoint
# (archa's compose: --disable-ingestor --enable-adminserver, and
# --disable-api-server --disable-syncer --ingestors=N) keep working: they are
# translated into one up-front --migrate plus one single-mode ragflow_server
# process per component. Any other arguments go to ragflow_server unchanged.
# -----------------------------------------------------------------------------
LEGACY_LAUNCH=0
for arg in "$@"; do
    case "$arg" in
        --disable-api-server|--disable-ingestor|--disable-syncer|--enable-adminserver|\
        --init-superuser|--init-model-provider-tables|--ingestors=*)
            LEGACY_LAUNCH=1
            ;;
    esac
done

if [[ "${LEGACY_LAUNCH}" -eq 0 ]]; then
    if [ "$#" -eq 0 ]; then
        echo "Starting nginx..."
        /usr/sbin/nginx -c /etc/nginx/nginx.conf
    fi
    exec bin/ragflow_server "$@"
fi

function usage() {
    echo "Usage: $0 [OPTIONS]"
    echo
    echo "  --disable-api-server                     Disables the web server (nginx + ragflow_server --api)."
    echo "  --disable-ingestor                       Disables ingestor."
    echo "  --disable-syncer                         Disables data source syncer."
    echo "  --enable-adminserver                     Runs the admin server (initializes the superuser if none exists)."
    echo "  --init-model-provider-tables             Run database migrations and exit."
    echo "  --init-superuser                         Accepted for compatibility; --admin initializes the superuser."
    echo "  --ingestors=<num>                        Number of ingestors to run."
    echo
    echo "  Without legacy flags, arguments go straight to ragflow_server (no arguments: all-in-one)."
    exit 1
}

ENABLE_ADMIN_SERVER=0
ENABLE_API_SERVER=1
ENABLE_INGESTOR=1
ENABLE_DATASYNC=1
INIT_MODEL_PROVIDER_TABLES=0
INGESTOR_NUMBER=1

for arg in "$@"; do
    case "$arg" in
        --disable-api-server)
            ENABLE_API_SERVER=0
            ;;
        --disable-ingestor)
            ENABLE_INGESTOR=0
            ;;
        --disable-syncer)
            ENABLE_DATASYNC=0
            ;;
        --enable-adminserver)
            ENABLE_ADMIN_SERVER=1
            ;;
        --init-model-provider-tables)
            INIT_MODEL_PROVIDER_TABLES=1
            ;;
        --init-superuser)
            ;;
        --ingestors=*)
            INGESTOR_NUMBER="${arg#*=}"
            ;;
        *)
            usage
            ;;
    esac
done

if ! [[ "${INGESTOR_NUMBER}" =~ ^[0-9]+$ ]]; then
    echo "--ingestors needs a number, got '${INGESTOR_NUMBER}'"
    usage
fi

# Single-mode processes refuse to start on an unmigrated database, so every
# container migrates before its first one. The migration lock does not wait: a
# second container that races the first retries until that one has finished.
function run_go_migrations() {
    local db_type="${DB_TYPE:-mysql}"
    db_type="${db_type,,}"
    if [[ "$db_type" == "gaussdb" || "$db_type" == "gauss" ]]; then
        # The Go migrations emit MySQL-only SQL and cannot run against a GaussDB
        # metadata database.
        echo "Skipping MySQL-specific database migrations for DB_TYPE=${DB_TYPE:-mysql}."
        return 0
    fi
    local attempt
    for (( attempt=1; attempt<=${MIGRATE_MAX_ATTEMPTS:-720}; attempt++ )); do
        echo "Running database migrations (attempt ${attempt})..."
        if bin/ragflow_server --migrate; then
            return 0
        fi
        sleep 5
    done
    echo "Database migrations did not succeed; giving up."
    return 1
}

run_with_restart() {
    local process_name="$1"
    shift

    while true; do
        echo "Attempt to start ${process_name}..."
        set +e
        "$@"
        local exit_code=$?
        set -e
        echo "${process_name} exited with code ${exit_code}. Restarting in 1 second..."
        sleep 1
    done
}

if [[ "${INIT_MODEL_PROVIDER_TABLES}" -eq 1 ]]; then
    run_go_migrations
    echo "Database migrations finished. Exiting."
    exit 0
fi

if [[ "${ENABLE_ADMIN_SERVER}" -eq 1 || "${ENABLE_API_SERVER}" -eq 1 || \
      "${ENABLE_DATASYNC}" -eq 1 || ( "${ENABLE_INGESTOR}" -eq 1 && "${INGESTOR_NUMBER}" -gt 0 ) ]]; then
    run_go_migrations
fi

if [[ "${ENABLE_ADMIN_SERVER}" -eq 1 ]]; then
    echo "Starting Admin go server..."
    run_with_restart "Admin go server" bin/ragflow_server --admin &
fi

if [[ "${ENABLE_API_SERVER}" -eq 1 ]]; then
    echo "Starting nginx..."
    /usr/sbin/nginx -c /etc/nginx/nginx.conf

    echo "Starting RAGFlow go server..."
    run_with_restart "RAGFlow go server" bin/ragflow_server --api &
fi

if [[ "${ENABLE_DATASYNC}" -eq 1 ]]; then
    echo "Starting data sync..."
    run_with_restart "RAGFlow syncer" bin/ragflow_server --syncer &
fi

if [[ "${ENABLE_INGESTOR}" -eq 1 ]]; then
    echo "Starting ${INGESTOR_NUMBER} ingestor worker(s)..."
    for (( i=0; i<INGESTOR_NUMBER; i++ ))
    do
        run_with_restart "ingestor" bin/ragflow_server --ingestor &
    done
fi

wait
