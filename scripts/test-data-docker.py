"""Run Data and storage checks in disposable local Docker databases."""
import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import time

ROOT = Path(__file__).resolve().parents[1]
MYSQL = "mysql:26.7.0"
POSTGRES = "postgres:17-alpine"

# Require each backend-specific subtest too. Go may pass the parent when all
# of its children skipped because a fixture variable was missing.
SOURCES = """
TestCrossSourceNavigationKeyTypes/mysql_edges
TestCrossSourceNavigationKeyTypes/postgres_edges
TestCrossSourceNavigationKeyTypes/two_mysql_uuid
TestCrossSourceNavigationKeyTypes/two_postgres_uuid
TestForwardFulltextStorageRequirements/postgresql
TestForwardFulltextStorageRequirements/wrong_ngram
TestMappedDataQualityEnforcesWrites/postgresql
TestMappedDataQualityExactDuplicatesAndPages/mysql/int64
TestMappedDataQualityExactDuplicatesAndPages/mysql/uuid
TestMappedDataQualityExactDuplicatesAndPages/postgresql/int64
TestMappedDataQualityExactDuplicatesAndPages/postgresql/uuid
TestMappedEnumReadQueryAndContinuation/postgresql
TestMappedForwardPublicationAndInterruptedMultiTableResume/mysql_to_postgresql
TestMappedImportMatchExactIdentity/mysql
TestMappedImportMatchExactIdentity/postgresql
TestMappedLinksExecuteDatabaseJoinsAndPermissions/postgresql
TestMappedSourceIntegration/mysql_to_postgresql
TestMySQLCrossSourceLinkNavigation
TestMySQLMappedWritesAndSourcePublication/cross_schema_cascade_visible_with_global_references
TestMySQLMappedWritesAndSourcePublication/hidden_trigger_requires_metadata_visibility
TestPostgresMappedCSVImport/column
TestPostgresMappedCSVImport/dedicated
TestPostgresMappedWritesAndPublication
TestPostgresRankRequiresTableAndSchemaPrivileges
TestRowQueryExplicitForwardSourcesIntegration/postgresql
TestRowQueryMappedMultiLinkIntegration/postgresql
TestRowQueryStringKeysUseExactComparisonsIntegration/postgresql
TestSourceCatalogRealDrivers/postgresql
TestSourceHTTPConnectionAndCatalogRealDrivers/postgresql
TestSourceQueryRealDrivers/postgresql
TestSourceVersionPrimaryPublicationIndexesAndTypedQuery/postgresql
TestSourceVersionsHTTPConfigurationChecksAndLegacy/postgresql
TestStorageMappingExternalCatalogRealDrivers/postgresql
""".split()

RECOVERY = ["TestMySQLTransactionLinksAfterThrottling/" + case
            for case in ("queue_timeout", "queue_full", "revoked_before_retry")]

CAPACITY = """
TestMySQLQueryCapacityBaseline
TestMySQLMixedWriteCapacityBaseline
TestMySQLConcurrentCapacityBaseline
TestCrossSourceRowCapacity/first_page
TestCrossSourceRowCapacity/continuation
TestCrossSourceRowCapacity/aggregate
TestCrossSourceRowCapacity/large_second_relation
TestCrossSourceRowCapacity/edge_budget
TestCrossSourceRowCapacity/aggregate_path_limit
""".split()


def docker(*args, sql=None, variables=None, timeout=60):
    result = subprocess.run(["docker", *args], input=sql, encoding="utf-8",
                            env={**os.environ, **(variables or {})}, capture_output=True,
                            timeout=timeout)
    if result.returncode:
        # Do not echo connection details, SQL or the container environment.
        raise RuntimeError(f"docker {args[0]} failed ({result.returncode})")
    return result.stdout.strip()


def require_local(images):
    host = None if os.environ.get("DOCKER_CONTEXT") else os.environ.get("DOCKER_HOST")
    host = host or docker("context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
    if not host.startswith(("unix://", "npipe://")):
        raise RuntimeError("use a local Docker socket or named pipe")
    for image in images:
        docker("image", "inspect", "--format", "{{.Id}}", image)


class Database:
    def __init__(self, cleanup, image, *options):
        self.password = secrets.token_hex(24)
        self.mysql = image == MYSQL
        port = "3306" if self.mysql else "5432"
        key = "MYSQL_ROOT_PASSWORD" if self.mysql else "POSTGRES_PASSWORD"
        self.id = docker("run", "-d", "--pull=never", "--cpus=1", "--memory=768m",
                         "--label", "ontology.data-drill="+secrets.token_hex(8),
                         "-p", "127.0.0.1::"+port, "-e", key, image, *options,
                         variables={key: self.password})
        if not re.fullmatch("[0-9a-f]{64}", self.id):
            raise RuntimeError("missing owned container ID")
        cleanup.callback(docker, "rm", "-f", "-v", self.id)
        self.address = docker("port", self.id, port+"/tcp")
        if not re.fullmatch(r"127\.0\.0\.1:\d+", self.address):
            raise RuntimeError("unexpected database binding")

    def sql(self, query):
        # TCP excludes the init-only local socket on first boot.
        if self.mysql:
            command = 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -h127.0.0.1 -uroot -N -B'
        else:
            command = 'PGPASSWORD="$POSTGRES_PASSWORD" exec psql -h127.0.0.1 -U postgres -XAt -v ON_ERROR_STOP=1'
        return docker("exec", "-i", self.id, "sh", "-ec", command, sql=query+"\n")

    def setup(self, databases):
        limit = time.monotonic()+120
        while True:
            try:
                version = self.sql("SELECT VERSION();" if self.mysql else "SHOW server_version;")
                break
            except RuntimeError:
                if time.monotonic() >= limit:
                    raise RuntimeError("database startup timed out") from None
                time.sleep(1)
        if not version.startswith("26.7." if self.mysql else "17."):
            raise RuntimeError("unexpected database release")
        print("MySQL" if self.mysql else "PostgreSQL", version, flush=True)
        self.sql("\n".join("CREATE DATABASE security_"+name+";" for name in databases))

    def dsn(self, database, user=None, password=None):
        if self.mysql:
            return f"{user or 'root'}:{password or self.password}@tcp({self.address})/security_{database}?parseTime=true"
        return f"postgres://postgres:{self.password}@{self.address}/security_{database}?sslmode=disable"


def fixtures(cleanup, capacity):
    require_local([MYSQL, POSTGRES])
    mysql = Database(cleanup, MYSQL)
    pg = Database(cleanup, POSTGRES)
    if capacity:
        mysql.setup(["platform"])
        pg.setup(["source"])
        return {"MYSQL_TEST_DSN": mysql.dsn("platform"), "POSTGRES_SOURCE_TEST_DSN": pg.dsn("source"),
                "ONTOLOGY_TEST_CAPACITY": "1"}

    wrong = Database(cleanup, MYSQL, "--ngram-token-size=3")
    mysql.setup(["platform", "source", "dedicated", "shared", "referencing"])
    pg.setup(["source", "other", "dedicated", "shared", "fulltext"])
    wrong.setup(["ngram"])
    limited = secrets.token_hex(24)
    mysql.sql(f"CREATE USER 'limited'@'%' IDENTIFIED BY '{limited}';\n"
              "GRANT SELECT, INSERT, UPDATE, DELETE ON security_dedicated.* TO 'limited'@'%';")
    return {
        "MYSQL_TEST_DSN": mysql.dsn("platform"),
        "MYSQL_SOURCE_TEST_DSN": mysql.dsn("source"),
        "MYSQL_INCOMPATIBLE_NGRAM_TEST_DSN": wrong.dsn("ngram"),
        "MAPPED_WRITE_TEST_DSN": mysql.dsn("dedicated"),
        "MAPPED_WRITE_LIMITED_TEST_DSN": mysql.dsn("dedicated", "limited", limited),
        "MAPPED_WRITE_REFERENCING_TEST_DSN": mysql.dsn("referencing"),
        "MAPPED_SHARED_WRITE_TEST_DSN": mysql.dsn("shared"),
        "POSTGRES_SOURCE_TEST_DSN": pg.dsn("source"),
        "POSTGRES_SECOND_SOURCE_TEST_DSN": pg.dsn("other"),
        "MAPPED_POSTGRES_WRITE_TEST_DSN": pg.dsn("dedicated"),
        "MAPPED_POSTGRES_SHARED_WRITE_TEST_DSN": pg.dsn("shared"),
        "FULLTEXT_POSTGRES_TEST_DSN": pg.dsn("fulltext"),
    }


def isolated_environment(settings):
    env = {k: v for k, v in os.environ.items()
           if not k.upper().endswith("DSN") and not k.upper().startswith(("ONTOLOGY_", "PG", "MYSQL_", "GOFLAGS"))}
    return {**env, "GOWORK": "off", "GOMAXPROCS": "2", **settings}


def verify(events, required, capacity):
    passed, missing, failures = set(), set(required), set()
    for event in events:
        test = event.get("Test")
        action = event["Action"]
        if action in ("fail", "skip"):
            failures.add(test or "package")
        if not test:
            if action == "pass":
                print(f"package_time={event['Elapsed']:.3f}s")
            continue
        if action == "pass":
            passed.add(test)
            missing.discard(test)
            print(f"PASS {test} {event['Elapsed']:.3f}s")
        if action != "output":
            continue
        line = event.get("Output", "").strip()
        # Print metrics only, never credentials, SQL, record values or response bodies.
        metric = re.fullmatch(r"[\w.]+_test\.go:\d+: (.+)", line)
        if metric and capacity and metric[1].startswith("fixed path exceeded request budget"):
            failures.add(test+"/fixed_path")
        if metric and capacity and re.fullmatch(
                r"(?:entity|continuation|aggregate|relation_filter|relation_aggregate|fixed_path|"
                r"(?:rows=|warmup=|concurrency=|mysql new connections=|fixed path exceeded request budget after )[a-z0-9= .µ]+)",
                metric[1]):
            print(test, metric[1])
        elif metric:
            score = re.fullmatch(r"real embedding model BAAI/bge-small-zh-v1.5 retrieved paraphrase, cosine=([0-9.]+)", metric[1])
            print(test, "cosine="+score[1] if score else line.split(": ", 1)[0])
    if missing or failures:
        raise RuntimeError("missing, failed or skipped: " + ", ".join(sorted(missing | failures)))
    print(f"verified={len(required)} top_level={sum('/' not in t for t in passed)} "
          f"subtests={sum('/' in t for t in passed)} skipped=0", flush=True)


MODELS = ["TestMySQLSemanticRealEmbeddingParaphrase", "TestMySQLKnowledgeRealModelsAndCurrentCitation"]


MYSQL_STORAGE = """
TestMySQLPlatformReconnect
TestMySQLORMAndSQLShareTransaction
TestMySQLMigrationConcurrentAndVerifiedRecovery
""".split()

POSTGRES_STORAGE = """
TestPostgreSQLPool
TestPostgreSQLTransactions
TestPostgreSQLMigrations
TestPostgreSQLPermissions
TestPostgreSQLMigrations/concurrent_setup
TestPostgreSQLMigrations/changed_and_unconfirmed
TestPostgreSQLMigrations/rollback_and_retry
TestPostgreSQLMigrations/cancel_blocked_ddl_and_resume
TestPostgreSQLMigrations/lock_timeout_and_release
TestPostgreSQLTransactions/commit_and_statement_visibility
TestPostgreSQLTransactions/callback_rollback
TestPostgreSQLTransactions/panic_rollback
TestPostgreSQLTransactions/unique_violation_rolls_back_both_writes
TestPostgreSQLTransactions/disconnect_before_commit_and_recover
""".split()


def storage_suite():
    with ExitStack() as cleanup:
        require_local([MYSQL, POSTGRES])
        mysql = Database(cleanup, MYSQL)
        pg = Database(cleanup, POSTGRES)
        mysql.setup(["storage"])
        pg.setup(["storage"])
        env = isolated_environment({"MYSQL_TEST_DSN": mysql.dsn("storage"),
                                    "POSTGRES_STORAGE_TEST_DSN": pg.dsn("storage")})
        for package, targets in [(".", MYSQL_STORAGE), ("./postgresql", POSTGRES_STORAGE)]:
            print("storage", package, flush=True)
            result = subprocess.run(["go", "-C", "libs/storage", "test", "-json", "-count=1",
                                     "-timeout=2m", package], env=env, cwd=ROOT,
                                    encoding="utf-8", capture_output=True, timeout=180)
            verify((json.loads(line) for line in result.stdout.splitlines()), targets, False)
            if result.returncode:
                raise RuntimeError("storage tests failed")


def selection(suite):
    # The regression run excludes only the separately measured suites.
    required = {"capacity": CAPACITY, "models": MODELS, "recovery": RECOVERY,
                "regression": SOURCES + RECOVERY}.get(suite, SOURCES)
    excluded = suite == "regression"
    cases = CAPACITY + MODELS if excluded else required
    roots = sorted({name.split("/")[0] for name in cases})
    return required, "-skip" if excluded else "-run", "^(" + "|".join(roots) + ")$"


def run(suite, model_root):
    if suite == "storage":
        return storage_suite()
    required, flag, pattern = selection(suite)
    with ExitStack() as cleanup:
        if suite in ("models", "recovery"):
            require_local([MYSQL])
            settings = {}
            if suite == "models":
                from data_test_models import local_models
                settings = local_models(cleanup, model_root)
            mysql = Database(cleanup, MYSQL)
            mysql.setup(["platform"])
            settings["MYSQL_TEST_DSN"] = mysql.dsn("platform")
        else:
            settings = fixtures(cleanup, suite == "capacity")
        env = isolated_environment(settings)
        result = subprocess.run(["go", "-C", "services/data", "test", "-json", "-count=1",
                                 "-timeout=12m", flag, pattern, "."],
                                env=env, cwd=ROOT, encoding="utf-8", capture_output=True, timeout=900)
        verify((json.loads(line) for line in result.stdout.splitlines()), required, suite == "capacity")
        if result.returncode:
            raise RuntimeError("Data test process failed")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("suite", choices=("storage", "sources", "regression", "capacity", "models", "recovery"))
    parser.add_argument("--model-root", type=Path, default=ROOT/".cache"/"semantic-models")
    try:
        args = parser.parse_args()
        run(args.suite, args.model_root)
    except (RuntimeError, subprocess.TimeoutExpired, ValueError, OSError) as error:
        sys.exit(str(error))
