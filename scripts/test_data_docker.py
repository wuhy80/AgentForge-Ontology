"""Unit checks for the isolated Data suites. No live Docker daemon required."""
from contextlib import ExitStack, redirect_stdout
from importlib.util import module_from_spec, spec_from_file_location
from io import StringIO
import os
from pathlib import Path
import re
import unittest
from unittest.mock import patch, call

spec = spec_from_file_location("data_drill", Path(__file__).with_name("test-data-docker.py"))
drill = module_from_spec(spec)
spec.loader.exec_module(drill)


class DataDrillTest(unittest.TestCase):
    def test_nested_skip_or_missing_does_not_pass_with_parent(self):
        parent = {"Action": "pass", "Test": "TestSource", "Elapsed": 0.2}
        child = {"Action": "pass", "Test": "TestSource/postgresql", "Elapsed": 0.1}
        with redirect_stdout(StringIO()):
            for events in ([parent], [parent, dict(child, Action="skip")],
                           [parent, child, {"Action": "skip", "Test": "TestSource/new"}],
                           [parent, child, {"Action": "fail"}]):
                with self.assertRaises(RuntimeError):
                    drill.verify(events, [child["Test"]], False)
            drill.verify([parent, child], [child["Test"]], False)

    def test_suite_selection_separates_capacity_and_models(self):
        required, flag, pattern = drill.selection("regression")
        self.assertEqual(flag, "-skip")
        self.assertEqual(required, drill.SOURCES + drill.SQLITE_REGRESSION + ["TestCloudDirectEndpoint", "TestWriteStatementsAttemptScope"] +
                         drill.RECOVERY + drill.DATA_MIGRATION_ROOTS +
                         drill.DATA_MIGRATION_CASES + drill.SAVED_STORES + drill.MANAGED_TABLES +
                         drill.MANAGED_READS + drill.MANAGED_WRITES + drill.MANAGED_RELATIONS +
                         drill.MANAGED_EDGES + drill.MANAGED_TRANSACTIONS + drill.MANAGED_COMPOSITION +
                         drill.MANAGED_CASCADE + drill.MANAGED_ADDITIONS + drill.MANAGED_ALTERATIONS + drill.MANAGED_RETIREMENT +
                         drill.SNAPSHOT_WORKERS + drill.CSV_WORKERS + drill.RECORD_COLLABORATION +
                         drill.LIFECYCLE_COMPUTE + drill.RECORD_LIFECYCLE + drill.LIFECYCLE_ROUTING + drill.STAGE_APPROVALS + drill.PROPERTY_FILES + drill.MAPPED_PLATFORM +
                         drill.MAPPED_COMMAND + drill.MAPPED_CSV + drill.DEFINITION_LIFECYCLE + drill.PLATFORM_CAPABILITIES +
                         drill.PLATFORM_QUALITY + drill.INHERITANCE + drill.RUNTIME_READS + drill.FULLTEXT + drill.SEMANTIC +
                         [case for case in drill.MAPPED_PROJECTION if case not in drill.SOURCES])
        cases, mode, recovery = drill.selection("recovery")
        self.assertEqual(mode, "-run")
        self.assertEqual(cases, drill.RECOVERY)
        for case in cases:
            self.assertRegex(case.split("/")[0], recovery)
        for name in required:
            self.assertNotRegex(name.split("/")[0], pattern)
        for suite in ("capacity", "data-cross-links-capacity", "models"):
            cases, flag, selected = drill.selection(suite)
            self.assertEqual(flag, "-run")
            for name in cases:
                root = name.split("/")[0]
                self.assertRegex(root, pattern)
                self.assertRegex(root, selected)
            self.assertIsNone(re.match(selected, root+"Other"))

    def test_regression_requires_sqlite_platforms_and_cloud_endpoints(self):
        required, _, _ = drill.selection("regression")
        for case in ("MappedPublicationQuery", "MappedWrites", "LinkNavigation", "LinkWrites"):
            for platform in ("mysql", "postgresql"):
                self.assertIn("TestSQLite"+case+"/"+platform, required)
        for case in ("TestSQLiteExactAggregate", "TestSQLiteLookupIndex", "TestCloudDirectEndpoint",
                     "TestSQLiteSharedSumAvg", "TestSQLiteSharedSumAvgEmptyAndStandalone", "TestSQLiteSharedSumAvgRows"):
            self.assertEqual(required.count(case), 1)

    def test_source_tls_requires_disposable_settings(self):
        case = "TestSourceCloudPostgresTLS"
        for suite in ("sources", "regression"):
            required, flag, pattern = drill.selection(suite)
            self.assertEqual(required.count(case), 1)
            self.assertEqual(bool(re.match(pattern, case)), flag == "-run")
        with patch.dict(os.environ, {"SOURCE_TLS_TEST_PORT": "unrelated",
                                     "SOURCE_TLS_TEST_CA": "unrelated",
                                     "SOURCE_TLS_TEST_PASSWORD": "unrelated"}):
            env = drill.isolated_environment({"SOURCE_TLS_TEST_PORT": "temporary"})
            self.assertEqual(env["SOURCE_TLS_TEST_PORT"], "temporary")
            self.assertNotIn("SOURCE_TLS_TEST_CA", env)
            self.assertNotIn("SOURCE_TLS_TEST_PASSWORD", env)

    def test_source_tls_cleans_public_ca_and_rejects_bad_output(self):
        key = "-----BEGIN PRIVATE KEY-----\nfixture\n-----END PRIVATE KEY-----\n"
        cert = "-----BEGIN CERTIFICATE-----\nfixture\n-----END CERTIFICATE-----"
        with patch.object(drill, "docker") as docker, patch.object(drill, "Database") as db:
            db.address = "127.0.0.1:54321"
            db.password = "temporary"
            db.sql.return_value = "on"
            docker.side_effect = [key+cert, "", "", "invalid"]
            with ExitStack() as cleanup:
                settings = drill.source_tls_fixture(cleanup, db, db)
                ca = Path(settings["SOURCE_TLS_TEST_CA"])
                self.assertEqual(ca.read_text().strip(), cert)
                self.assertEqual(settings["SOURCE_TLS_TEST_PORT"], "54321")
                self.assertEqual(docker.call_args_list[1].kwargs["sql"], key)
                with self.assertRaisesRegex(RuntimeError, "invalid temporary TLS certificate"):
                    drill.source_tls_fixture(cleanup, db, db)
            self.assertFalse(ca.exists())

    def test_registry_matrix_and_quota_cannot_skip(self):
        required, flag, pattern = drill.selection("data-registry")
        self.assertEqual(flag, "-run")
        self.assertEqual(len(required), len(set(required)))
        for platform, prefix in (("MySQL", "Test"), ("PostgreSQL", "TestPostgreSQL")):
            for source in ("mysql", "postgresql"):
                self.assertIn(prefix+"SourceHTTPConnectionAndCatalogRealDrivers/"+source, required)
            for case in ("concurrent_tenant_quota", "schema_binding", "link_binding"):
                self.assertIn("Test"+platform+"SourceRegistryLimits/"+case, required)
            self.assertIn("Test"+platform+"SourceConfigurationLifecycleIsolationAndBoundEndpoint", required)
        for case in required:
            self.assertRegex(case.split("/")[0], pattern)
            for suite in ("sources", "regression"):
                self.assertIn(case, drill.selection(suite)[0])
        self.assertNotRegex("TestPostgreSQLDataCore", pattern)
        self.assertNotRegex("TestSourceQueryRealDrivers", pattern)

    def test_saved_platforms_cover_template_impact_and_snapshot_stores(self):
        required, flag, pattern = drill.selection("data-saved")
        self.assertEqual(flag, "-run")
        self.assertEqual(len(required), len(set(required)))
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("SavedQueryStore/concurrent_per-owner_quota", "SavedQueryImpactStore/join",
                         "SavedQueryImpactStore/enum", "SavedQueryImpactStore/admission_lock",
                         "SavedSnapshotStore", "SavedSnapshotStore/worker_lease_takeover"):
                self.assertIn("Test"+driver+case, required)
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
            self.assertNotIn(name, drill.selection("sources")[0])
        self.assertNotRegex("TestMySQLSourceRegistryLimits", pattern)

    def test_managed_publication_requires_real_constraints_and_recovery(self):
        required, flag, pattern = drill.selection("data-managed")
        self.assertEqual(flag, "-run")
        for case in ("Catalog/FK_delete_rule", "Recovery", "Publication/constraints", "LinkTables/N:M/context"):
            self.assertIn("TestPostgreSQLManaged"+case, required)
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLSavedSnapshotStore", pattern)

    def test_read_suite_includes_both_platforms_and_cursors(self):
        required, flag, pattern = drill.selection("data-reads")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("QueryReads/revoked_cursor", "QueryReads/decimal_desc", "SavedReads", "AggregateReads/group_pages"):
                self.assertIn("Test"+driver+"Managed"+case, required)
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLManagedRecovery", pattern)

    def test_write_suite_checks_both_platforms_and_conditions(self):
        required, flag, pattern = drill.selection("data-writes")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("Mutations/concurrent_create_replay", "Mutations/atomic_rollback",
                         "HistoryReads", "HistoryRestore", "WriteMentions", "MutationLimits/foreign_key", "MutationLimits/unsigned_history"):
                self.assertIn("Test"+driver+"Managed"+case, required)
        self.assertIn("TestPostgreSQLManagedMutationConditions/adjacent_decimal", required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLManagedQueryReads", pattern)

    def test_relation_suite_requires_both_drivers(self):
        required, flag, pattern = drill.selection("data-relations")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("ContextReads", "RelationIsolation", "RelationReads/ViaDirectionsAndCursor", "RowReads"):
                self.assertIn("Test"+driver+"Managed"+case, required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLManagedMutations", pattern)

    def test_edge_suite_requires_both_drivers(self):
        required, flag, pattern = drill.selection("data-edges")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("Mutations/ConcurrentETag", "Mutations/Cardinality/N:1",
                         "Mutations/ContextDAG", "Order/Authorization", "Validity/IntervalsAndRollback"):
                self.assertIn("Test"+driver+"ManagedLink"+case, required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLManagedRelationReads", pattern)

    def test_transaction_suite_requires_both_drivers(self):
        required, flag, pattern = drill.selection("data-transactions")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("ObjectTransactions/UniqueConflictRollback", "MixedTransactions/EndpointReferencesAndRecovery",
                         "MixedTransactions/RollbackAndFailureReceipts", "TransactionReceipts/ConcurrentSameKey",
                         "TransactionReceipts/PrecommitRevocation", "TransactionReceipts/ProgressCanceled",
                         "TemporalTransactions", "OrderedTransactions", "TransactionDeleteAccess",
                         "TransactionContexts/ContextReadRevocation", "TransactionContexts/FailedReceiptAfterContextLoss"):
                self.assertIn("Test"+driver+"Managed"+case, required)
        self.assertIn("TestPostgreSQLManagedCompositionRejection/cascadeWithoutComposition", required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLManagedLinkOrder", pattern)

    def test_composition_suite_requires_both_drivers(self):
        required, flag, pattern = drill.selection("data-composition")
        self.assertEqual(flag, "-run")
        self.assertIn("TestPostgreSQLManagedCompositionPublication", required)
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("UniqueOwnership", "BatchOwnership", "ConcurrentCycle", "TransferAndRollback", "RequiredOwnerCreation", "RequiredOwnerFinalState"):
                self.assertIn("Test"+driver+"ManagedComposition/"+case, required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLManagedCompositionRejection", pattern)

    def test_cascade_suite_requires_both_drivers(self):
        required, flag, pattern = drill.selection("data-cascade")
        self.assertIn("TestPostgreSQLManagedCascadeReferences/MissingUnrelatedFK", required)
        self.assertIn("TestPostgreSQLManagedCascadeReferences/TenantIsolation", required)
        self.assertIn("TestPostgreSQLManagedCascadeReferences/IncomingEdgeFK", required)
        self.assertIn("TestPostgreSQLManagedCascadeReferences/PendingComputation", required)
        self.assertIn("TestPostgreSQLManagedCascadeReferences/ContextOnly", required)
        self.assertIn("TestPostgreSQLManagedCascadeReferences/CorruptGateAndMissingFKs", required)
        self.assertIn("TestPostgreSQLManagedCascadeSavepoint", required)
        self.assertIn("TestMySQLCascadeBatchRecoveryAndRollback", required)
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("HTTP", "/PreviewConfirmReplay", "/Authorization", "/ETagChanges",
                         "/SessionRollback", "/AdditionalReferences", "/BatchRecovery", "/CorruptReceipt"):
                self.assertIn("Test"+driver+"ManagedCascade"+case, required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLManagedComposition", pattern)

    def test_addition_requires_live_postgres_and_recovery(self):
        required, flag, pattern = drill.selection("data-addition")
        self.assertEqual(flag, "-run")
        self.assertIn("TestPostgreSQLManagedAddition", required)
        for case in ("NewTableRejectsCopy", "DriftAndNameConflict", "GateRollback", "ConcurrentResume"):
            self.assertIn("TestPostgreSQLManagedAdditionRecovery/"+case, required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLManagedPublication", pattern)

    def test_alteration_requires_postgres_impact_and_recovery(self):
        required, flag, pattern = drill.selection("data-alteration")
        self.assertEqual(flag, "-run")
        self.assertEqual(len(required), len(set(required)))
        for case in ("/Combined", "/RebindIndexes", "Impact/SavedAfterPreview", "Impact/CSVRemainingChunks",
                     "Impact/UnreadableCSVPlan", "Impact/CSVScanBudget", "Recovery/WidenAndRebind",
                     "Recovery/TextToLongtextOnly", "Recovery/RebindOnly"):
            self.assertIn("TestPostgreSQLManagedAlteration"+case, required)
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLManagedAddition", pattern)

    def test_snapshot_queue_and_live_polling_are_required(self):
        required, flag, pattern = drill.selection("data-snapshot-worker")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for suffix in ("Worker", "Queue", "Queue/SkipLocked", "Queue/LockedExpiry", "Queue/BoundedPurge", "Queue/CorruptParameters"):
                name = "Test"+driver+"ManagedSnapshot"+suffix
                self.assertIn(name, required)
                self.assertIn(name, drill.selection("regression")[0])
                self.assertRegex(name.split("/")[0], pattern)
        self.assertNotRegex("TestMySQLManagedSavedReads", pattern)

    def test_csv_snapshot_http_uses_isolated_dbs_and_checks_each_case(self):
        with patch.object(drill, "require_local"), patch.object(drill, "Database") as db, \
                patch.object(drill, "start_opa", return_value="isolated"), \
                patch.object(drill.subprocess, "run") as run, patch.object(drill, "verify") as verify:
            db.return_value.dsn.side_effect = lambda name: name
            run.return_value.returncode = 0
            run.return_value.stdout = ""
            drill.run("data-queue-http", None, None)
        env = run.call_args.kwargs["env"]
        self.assertEqual(env["ONTOLOGY_TEST_METADATA_DSN"], "metadata")
        self.assertEqual(env["ONTOLOGY_TEST_DATA_DSN"], "platform")
        self.assertEqual(env["ONTOLOGY_TEST_CSV_SOURCE_DSN"], "csv_dedicated")
        self.assertEqual(env["ONTOLOGY_TEST_SHARED_CSV_SOURCE_DSN"], "csv_shared")
        self.assertEqual(env["ONTOLOGY_TEST_OPA_URL"], "isolated")
        self.assertNotIn("DATA_TEST_CSV_WORKER", env)
        self.assertNotIn("DATA_TEST_SNAPSHOT_WORKER", env)
        args = run.call_args.args[0]
        pattern = args[args.index("-run")+1].split("/")[1]
        root = "TestModelEvolutionSessionsAndOPAEndToEnd"
        for name in ("HelpExamples", "CSVImport", "CSVFieldReplacement", "MappedCSVImport",
                     "SharedCSVImport", "MultiSourceCSVImport", "SavedQuerySnapshot"):
            self.assertRegex(name, pattern)
            self.assertIn(root+"/"+name, verify.call_args.args[1])
        for name in ("OntologySQLFromGuide", "CSVFromGuide"):
            self.assertIn(root+"/HelpExamples/"+name, verify.call_args.args[1])

    def test_collaboration_http_requires_both_checks_without_external_sources(self):
        with patch.object(drill, "require_local"), patch.object(drill, "Database") as db, \
                patch.object(drill, "start_opa", return_value="isolated"), \
                patch.object(drill.subprocess, "run") as run, patch.object(drill, "verify") as verify:
            db.return_value.dsn.side_effect = lambda name: name
            run.return_value.returncode = 0
            run.return_value.stdout = ""
            drill.run("data-collaboration-http", None, None)
        env = run.call_args.kwargs["env"]
        self.assertEqual(env["ONTOLOGY_TEST_METADATA_DSN"], "metadata")
        self.assertEqual(env["ONTOLOGY_TEST_DATA_DSN"], "platform")
        self.assertEqual(env["ONTOLOGY_TEST_OPA_URL"], "isolated")
        self.assertNotIn("ONTOLOGY_TEST_CSV_SOURCE_DSN", env)
        args = run.call_args.args[0]
        pattern = args[args.index("-run")+1].split("/")[1]
        for case in ("RecordCommentReplies", "RecordCollaboration"):
            self.assertRegex(case, pattern)
            self.assertIn("TestModelEvolutionSessionsAndOPAEndToEnd/"+case, verify.call_args.args[1])

    def test_collaboration_includes_ordinary_approvals_comments_and_inbox(self):
        required, flag, pattern = drill.selection("data-collaboration")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for name in ("Comments", "Comments/ThreadAndDelete", "Comments/Authorization",
                         "Comments/Pagination", "RecordNotifications", "RecordApprovals",
                         "RecordApprovals/SubmitReturnApprove", "RecordApprovals/ConcurrentDecision",
                         "RecordApprovals/RowAccessAndRollback", "RecordApprovals/TenantIsolation"):
                self.assertIn("Test"+driver+"Managed"+name, required)
        self.assertIn("TestPostgreSQLManagedComments/Validation", required)
        self.assertIn("TestPostgreSQLManagedRecordApprovals/PostgreSQLGuards", required)
        self.assertEqual(len(required), len(set(required)))
        for test in required:
            self.assertRegex(test.split("/")[0], pattern)
            self.assertIn(test, drill.selection("regression")[0])
        self.assertNotRegex("TestMySQLManagedCSVWorker", pattern)

    def test_lifecycle_compute_requires_enqueuing_delivery_and_loop_on_both_platforms(self):
        required, flag, pattern = drill.selection("data-lifecycle-compute")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("Enqueue/Rollback", "Enqueue/MissingSession", "Delivery/InvalidFailureCodes",
                         "Delivery/InvalidEventsDoNotBlockOtherTenant", "Delivery/QueuedRunningSucceeded",
                         "Worker/CancelAndRestart", "Worker/SlowDeliveryYieldsToNextTenant", "Worker/LateReceiptRevision"):
                self.assertIn("Test"+driver+"LifecycleCompute"+case, required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLManagedCSVWorker", pattern)

    def test_lifecycle_repeat_requires_exact_sample_counts(self):
        cases = drill.LIFECYCLE_REPEAT
        self.assertEqual(len(set(cases)), 4)
        samples = [{"Action": "pass", "Test": name, "Elapsed": i / 100}
                   for name in cases for i in range(20, 0, -1)]
        complete = samples + [{"Action": "pass", "Elapsed": 9.12}]
        out = StringIO()
        with redirect_stdout(out):
            drill.lifecycle_repeat_metrics(complete)
        self.assertEqual(out.getvalue().count("count=20 median=0.105s p95=0.190s max=0.200s"), 4)
        for broken in (samples, complete[1:], complete+[samples[0]], complete+[{"Action": "skip"}],
                       complete+[{"Action": "fail"}]):
            with self.assertRaises(RuntimeError):
                drill.lifecycle_repeat_metrics(broken)

    def test_lifecycle_http_requires_mysql_login_opa_and_stage_checks(self):
        with patch.object(drill, "managed_workflow_http_suite") as suite:
            drill.run("data-lifecycle-http", None, None)
        suite.assert_called_once_with(["GroupStageApprovals", "ConditionalLifecycle"])

    def test_routing_repeat_requires_both_stores_and_only_logs_status_codes(self):
        with patch.object(drill, "lifecycle_repeat_suite") as suite:
            drill.run("data-routing-repeat", None, None)
        suite.assert_called_once_with("data-routing-repeat")
        self.assertEqual(len(set(drill.ROUTING_REPEAT)), 4)
        name = "TestMySQLLifecycleRoutingPrecisionDefaultAndRollback"
        line = "lifecycle_routing_mysql_test.go:97: concurrent route: map[204:1 409:1]"
        self.assertEqual(drill.routing_status(name, line), "concurrent route: map[204:1 409:1]")
        self.assertIsNone(drill.routing_status(name, line+" extra"))
        self.assertIsNone(drill.routing_status("TestUnrelated", line))
        self.assertIsNone(drill.routing_status(name, line.replace("204", "text")))
        with self.assertRaises(RuntimeError):
            drill.lifecycle_repeat_metrics([{"Action": "pass", "Elapsed": 1}], drill.ROUTING_REPEAT)

    def test_readiness_metrics_require_both_platforms_and_ordered_ranks(self):
        mysql = "BenchmarkDataReadiness/mysql-2   500  171000 ns/op  98000 p50-ns  210000 p95-ns  300000 p99-ns"
        pg = mysql.replace("mysql-2", "postgresql")
        result = drill.readiness_metrics(mysql+"\n"+pg)
        self.assertEqual(result["mysql"], [98000, 210000, 300000])
        for bad in ("", pg.replace("500 ", "499 "), pg.replace("98000", "300001"), pg+"\n"+pg):
            with self.assertRaises(RuntimeError):
                drill.readiness_metrics(mysql+"\n"+bad)

    def test_process_latency_requires_complete_valid_pairs(self):
        events = []
        for driver in ("MySQL", "PostgreSQL"):
            name = "TestDataServerProcess/"+driver
            events.extend([{"Action": "output", "Test": name,
                            "Output": "data_server_process_test.go:80: samples=100 rows=1 p50_ns=2 p95_ns=4 p99_ns=5"},
                           {"Action": "pass", "Test": name}])
        self.assertEqual(len(drill.process_latency_metrics(events)), 2)
        for invalid in (events[:2], events[:-1], events + [events[0]], events + [{"Action": "fail"}],
                        [dict(events[0], Output=events[0]["Output"].replace("p95_ns=4", "p95_ns=1"))]+events[1:]):
            with self.assertRaises(RuntimeError):
                drill.process_latency_metrics(invalid)

    def test_fulltext_latency_requires_two_full_pages(self):
        events = []
        for driver in ("mysql", "postgresql"):
            name = "TestDataFulltextLatency/"+driver
            events.extend([{"Action": "output", "Test": name,
                            "Output": "fulltext_latency_test.go:60: samples=100 rows=120 page=25 p50_ns=2 p95_ns=4 p99_ns=5"},
                           {"Action": "pass", "Test": name}])
        self.assertEqual(len(drill.fulltext_latency_metrics(events)), 2)
        for invalid in (events[:2], events[:-1], events + [events[0]], events + [{"Action": "fail"}],
                        [dict(events[0], Output=events[0]["Output"].replace("page=25", "page=24"))]+events[1:]):
            with self.assertRaises(RuntimeError):
                drill.fulltext_latency_metrics(invalid)

    def test_projection_latency_requires_two_full_pages(self):
        events = []
        for driver in ("mysql", "postgresql"):
            name = "TestDataProjectionLatency/"+driver
            events.extend([{"Action": "output", "Test": name,
                            "Output": "projection_latency_test.go:60: samples=100 rows=120 page=50 p50_ns=2 p95_ns=4 p99_ns=5"},
                           {"Action": "pass", "Test": name}])
        self.assertEqual(len(drill.projection_latency_metrics(events)), 2)
        for invalid in (events[:2], events[:-1], events + [events[0]], events + [{"Action": "fail"}],
                        [dict(events[0], Output=events[0]["Output"].replace("page=50", "page=49"))]+events[1:]):
            with self.assertRaises(RuntimeError):
                drill.projection_latency_metrics(invalid)

    def test_quality_latency_uses_only_validated_pages(self):
        events = []
        for driver in ("mysql", "postgresql"):
            name = "TestDataQualityPageLatency/"+driver
            events.extend([{"Action": "output", "Test": name,
                            "Output": "quality_latency_test.go:80: samples=100 rows=100 issues=15 p50_ns=2 p95_ns=4 p99_ns=5"},
                           {"Action": "pass", "Test": name}])
        self.assertEqual(len(drill.quality_latency_metrics(events)), 2)
        for invalid in (events[:2], events[:-1], events + [events[0]], events + [{"Action": "skip"}]):
            with self.assertRaises(RuntimeError):
                drill.quality_latency_metrics(invalid)

    def test_subtype_latency_needs_both_queries_on_both_platforms(self):
        events = []
        for driver in ("mysql", "postgresql"):
            for mode in ("page", "aggregate"):
                name = f"TestDataSubtypeLatency/{driver}/{mode}"
                events.extend([{"Action": "output", "Test": name,
                                "Output": "subtype_latency_test.go:90: samples=100 rows=120 p50_ns=2 p95_ns=4 p99_ns=5"},
                               {"Action": "pass", "Test": name}])
        self.assertEqual(len(drill.subtype_latency_metrics(events)), 4)
        for invalid in (events[:-2], events[:-1], events + [events[0]], events + [{"Action": "fail"}],
                        [dict(events[0], Output=events[0]["Output"].replace("p95_ns=4", "p95_ns=6"))] + events[1:]):
            with self.assertRaises(RuntimeError):
                drill.subtype_latency_metrics(invalid)

    def test_projection_requires_both_platforms_and_both_sources(self):
        required, flag, pattern = drill.selection("data-projection")
        self.assertEqual(flag, "-run")
        for platform in ("", "PostgreSQL"):
            for driver in ("mysql", "postgresql"):
                for prefix in ("SourceIntegration", "ForwardPublicationAndInterruptedMultiTableResume"):
                    self.assertIn("Test"+platform+"Mapped"+prefix+"/mysql_to_"+driver, required)
        for case in required:
            self.assertRegex(case.split("/")[0], pattern)
            self.assertEqual(drill.selection("regression")[0].count(case), 1)

    def test_mapped_command_requires_both_sources_and_own_binary(self):
        required, flag, pattern = drill.selection("data-mapped-command")
        self.assertEqual(flag, "-run")
        self.assertEqual(required, ["TestPostgreSQLMappedWriteCommand/"+s+"/"+mode
                                    for s in ("mysql", "postgresql") for mode in ("dedicated", "column")])
        for case in required:
            self.assertRegex(case.split("/")[0], pattern)
            self.assertIn(case, drill.selection("regression")[0])
        with patch.dict(os.environ, {"ONTOLOGY_TEST_DATA_BINARY": "ambient", "ONTOLOGY_DATA_POSTGRES_DSN": "ambient"}):
            with patch.object(drill, "fixtures", return_value={}), \
                    patch.object(drill, "build_data_binary", return_value="isolated") as build, \
                    patch.object(drill.subprocess, "run") as command:
                command.return_value.stdout = ""
                with self.assertRaisesRegex(RuntimeError, "missing"):
                    drill.run("data-mapped-command", None, None)
                build.assert_called_once()
                env = command.call_args.kwargs["env"]
                self.assertEqual(env["ONTOLOGY_TEST_DATA_BINARY"], "isolated")
                self.assertNotIn("ONTOLOGY_DATA_POSTGRES_DSN", env)

    def test_mapped_fulltext_requires_both_platforms_and_directions(self):
        required, flag, pattern = drill.selection("data-mapped-fulltext")
        self.assertEqual(flag, "-run")
        self.assertEqual(len(required), 39)
        for platform in ("mysql", "postgresql"):
            for mode in ("no_gate", "initialized"):
                self.assertIn("TestForwardFulltextTwoConnectionPool/"+platform+"/"+mode, required)
        for case in required:
            self.assertRegex(case.split("/")[0], pattern)
            for suite in ("sources", "regression", "data-mapped-fulltext"):
                self.assertEqual(drill.selection(suite)[0].count(case), 1)
        for platform in ("MySQL", "PostgreSQL"):
            self.assertIn("Test"+platform+"MappedFulltextReadOnlyAndMixedPagination", required)
            self.assertIn("Test"+platform+"ForwardFulltextPartialDDLOnlyResumesOriginalOperation", required)
            self.assertIn("Test"+platform+"ForwardFulltextRejectsPreexistingTargetBeforeAdmission/initialized", required)
        self.assertIn("TestPostgreSQLForwardFulltextStorageRequirements/wrong_ngram", required)

    def test_mapped_fulltext_latency_requires_four_combinations(self):
        events = []
        for platform in ("mysql", "postgresql"):
            for mode in ("forward", "reverse"):
                name = "TestDataMappedFulltextLatency/"+platform+"/"+mode
                events.extend([{"Action": "output", "Test": name,
                                "Output": "mapped_fulltext_latency_test.go:91: samples=100 rows=120 page=25 p50_ns=2 p95_ns=4 p99_ns=5"},
                               {"Action": "pass", "Test": name}])
        self.assertEqual(len(drill.mapped_fulltext_latency_metrics(events)), 4)
        for bad in (events[:-2], events[:-1], events+[events[0]], events+[{"Action": "skip"}]):
            with self.assertRaises(RuntimeError):
                drill.mapped_fulltext_latency_metrics(bad)

    def test_mapped_link_latency_requires_four_driver_pairs(self):
        events = []
        for platform in ("mysql", "postgresql"):
            for driver in ("mysql", "postgresql"):
                name = "TestDataMappedLinksLatency/"+platform+"/"+driver
                events.extend([{"Action": "output", "Test": name,
                                "Output": "mapped_links_latency_test.go:80: samples=100 edges=120 page=25 p50_ns=2 p95_ns=4 p99_ns=5"},
                               {"Action": "pass", "Test": name}])
        self.assertEqual(len(drill.mapped_links_latency_metrics(events)), 4)
        for bad in (events[:-2], events[:-1], events+[events[0]], events+[{"Action": "skip"}]):
            with self.assertRaises(RuntimeError):
                drill.mapped_links_latency_metrics(bad)

    def test_cross_source_latency_requires_both_junction_locations(self):
        events = []
        for platform in ("mysql", "postgresql"):
            for location in ("source_edges", "target_edges"):
                name = "TestDataCrossSourceLinksLatency/"+platform+"/"+location
                events.extend([{"Action": "output", "Test": name,
                                "Output": "cross_source_links_latency_test.go:97: samples=100 edges=120 page=25 p50_ns=2 p95_ns=4 p99_ns=5"},
                               {"Action": "pass", "Test": name}])
        self.assertEqual(len(drill.cross_source_links_latency_metrics(events)), 4)
        for bad in (events[:-2], events[:-1], events+[events[0]], events+[{"Action": "skip"}]):
            with self.assertRaises(RuntimeError):
                drill.cross_source_links_latency_metrics(bad)

    def test_cross_source_capacity_keeps_original_suite_mysql_only(self):
        required, mode, pattern = drill.selection("data-cross-links-capacity")
        self.assertEqual(mode, "-run")
        self.assertEqual(len(set(required)), 12)
        for name in required:
            root = name.split("/")[0]
            self.assertRegex(root, pattern)
            self.assertEqual(name in drill.CAPACITY, root == "TestCrossSourceRowCapacity")

    def test_cross_source_links_required_on_both_platforms(self):
        required, flag, pattern = drill.selection("data-cross-links")
        self.assertEqual(flag, "-run")
        self.assertEqual(len(required), 15)
        for case in required:
            self.assertRegex(case.split("/")[0], pattern)
            for suite in ("sources", "regression", "data-cross-links"):
                self.assertEqual(drill.selection(suite)[0].count(case), 1)
        for root in ("TestCrossSourceNavigationKeyTypes", "TestPostgreSQLCrossSourceNavigationKeyTypes"):
            for suffix in ("", "/mysql_edges", "/postgres_edges", "/two_mysql_uuid", "/two_postgres_uuid"):
                self.assertIn(root+suffix, required)
        self.assertIn("TestPostgreSQLCrossSourceLinkLifecycle/postgres_edges", required)
        self.assertIn("TestPostgreSQLCrossSourceLinkLifecycle/mysql_edges", required)

    def test_mapped_links_cover_both_platforms_and_sources(self):
        required, flag, pattern = drill.selection("data-mapped-links")
        self.assertEqual(flag, "-run")
        for root in ("TestMappedLinksExecuteDatabaseJoinsAndPermissions", "TestPostgreSQLPlatformMappedLinks", "TestPostgreSQLMappedLinkLifecycle"):
            self.assertRegex(root, pattern)
            for suffix in ("", "/mysql", "/postgresql"):
                for suite in ("sources", "regression", "data-mapped-links"):
                    self.assertEqual(drill.selection(suite)[0].count(root+suffix), 1)
        self.assertEqual(len(required), 9)

    def test_semantic_includes_postgres_and_mysql_controls(self):
        required, flag, pattern = drill.selection("data-semantic")
        self.assertEqual(flag, "-run")
        for item in ("TestMySQLSemanticDimensionAcrossBatchesAndCache", "TestPostgreSQLSemanticSearchHybridAndKnowledge",
                     "TestPostgreSQLSemanticMissingIndex", "TestPostgreSQLSemanticCacheUpdateAndPruning",
                     "TestPostgreSQLSemanticCompleteDomainBudgets/bytes", "TestPostgreSQLSemanticDimensionAcrossBatchesAndCache"):
            self.assertIn(item, required)
        for case in required:
            self.assertRegex(case.split("/")[0], pattern)
            self.assertIn(case, drill.selection("regression")[0])
        self.assertFalse(set(required) & set(drill.MODELS))

    def test_semantic_latency_requires_two_drivers_and_three_modes(self):
        events = []
        for driver in ("mysql", "postgresql"):
            for mode in ("semantic", "hybrid", "answer"):
                name = "TestDataSemanticLatency/"+driver+"/"+mode
                events.extend([{"Action": "output", "Test": name,
                                "Output": "semantic_latency_test.go:60: samples=100 rows=40 visible=32 p50_ns=2 p95_ns=4 p99_ns=5"},
                               {"Action": "pass", "Test": name}])
        self.assertEqual(len(drill.semantic_latency_metrics(events)), 6)
        for invalid in (events[:6], events[:-2], events[:-1], events+[events[0]], events+[{"Action": "skip"}],
                        [dict(events[0], Output=events[0]["Output"].replace("visible=32", "visible=31"))]+events[1:]):
            with self.assertRaises(RuntimeError):
                drill.semantic_latency_metrics(invalid)

    def test_fulltext_includes_mysql_controls_and_postgres_drift(self):
        required, flag, pattern = drill.selection("data-fulltext")
        self.assertEqual(flag, "-run")
        for item in ("TestMySQLFulltextRebuildAndResume", "TestPostgreSQLFulltextIndexDrift/wrong_field",
                     "TestPostgreSQLFulltextLockConflict", "TestPostgreSQLFulltextTermsAndPagination", "TestPostgreSQLFulltextRebuildAndRollback"):
            self.assertIn(item, required)
        for case in required:
            self.assertRegex(case.split("/")[0], pattern)
            self.assertIn(case, drill.selection("regression")[0])

    def test_runtime_and_process_require_separate_backends(self):
        required, flag, pattern = drill.selection("data-runtime")
        self.assertIn("TestInstancePathPlatforms", required)
        self.assertIn("TestMySQLManagedLinkNeighborhood", required)
        self.assertEqual(flag, "-run")
        for name in ("InternalObjectValue", "InternalCurrentRecord", "NeighborhoodTraversal",
                     "RelationCalculationReads", "RelationCalculationMultiHop", "RuntimeFormGate",
                     "RuntimeSearchGuards", "StorageMappingCatalog"):
            self.assertIn("TestPostgreSQL"+name, required)
        for case in required:
            self.assertRegex(case, pattern)
            self.assertIn(case, drill.selection("regression")[0])
        with patch.object(drill, "data_process_suite") as process:
            drill.run("data-process", None, None)
            process.assert_called_once_with()

    def test_inheritance_covers_both_drivers_and_first_publication(self):
        required, flag, pattern = drill.selection("data-inheritance")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("GlobalOrderingPaginationAndAggregate", "PermissionsFamilyChangesAndAbstractWrites",
                         "InheritedCalculationFilterAndSort", "NullSortAndPerTypeRows"):
                self.assertIn("Test"+driver+"Subtype"+case, required)
        self.assertIn("TestPostgreSQLManagedInheritanceDDL", required)
        self.assertIn("TestPostgreSQLManagedInheritancePublication", required)
        for case in required:
            self.assertIn(case, drill.selection("regression")[0])
            self.assertRegex(case.split("/")[0], pattern)

    def test_data_quality_includes_managed_and_mapped_sources(self):
        required, flag, pattern = drill.selection("data-quality")
        self.assertEqual(flag, "-run")
        for driver in ("mysql", "postgresql"):
            for mode in ("dedicated", "column"):
                self.assertIn("TestPostgreSQLMappedDataQuality/"+driver+"/"+mode, required)
            for key in ("int64", "uuid"):
                self.assertIn("TestMappedDataQualityExactDuplicatesAndPages/"+driver+"/"+key, required)
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("ScopePrecisionAndCorrection", "HiddenRulesRowsAndCursor",
                         "EnforcementRollbackReplayAndDelete", "RechecksAuthorization"):
                self.assertIn("Test"+driver+"DataQuality"+case, required)
        for case in required:
            self.assertIn(case, drill.selection("regression")[0])
            self.assertRegex(case.split("/")[0], pattern)

    def test_readiness_uses_separate_postgres_database(self):
        required, flag, pattern = drill.selection("data-capabilities")
        self.assertEqual(flag, "-run")
        for case in ("TestDataPlatformCapabilities/mysql", "TestDataPlatformCapabilities/postgresql",
                     "TestPostgreSQLDataReadiness"):
            self.assertIn(case, required)
            self.assertIn(case, drill.selection("regression")[0])
            self.assertRegex(case.split("/")[0], pattern)
        with patch.object(drill, "require_local"), patch.object(drill, "Database") as database, \
                patch.object(drill.subprocess, "run") as run:
            database.return_value.dsn.side_effect = lambda name: name
            run.return_value.returncode = 0
            settings = drill.fixtures(None, "data-capabilities")
            self.assertEqual(settings["DATA_POSTGRES_READY_TEST_DSN"], "readiness")
            self.assertEqual(settings["DATA_POSTGRES_MANAGED_TEST_DSN"], "registry")
            self.assertEqual([item.kwargs["env"]["ONTOLOGY_DATA_POSTGRES_DSN"] for item in run.call_args_list],
                             ["registry", "readiness"])

    def test_data_definition_lifecycle_uses_both_platforms(self):
        required, flag, pattern = drill.selection("data-definition-lifecycle")
        self.assertEqual(flag, "-run")
        expected = ["TestPostgreSQLManagedLinkLifecycle/"+case for case in ("Link", "Composition", "EndpointDelivery")]
        for driver in ("mysql", "postgresql"):
            for mode in ("dedicated", "column"):
                expected.append("TestPostgreSQLMappedSchemaLifecycle/"+driver+"/"+mode)
        for case in expected + ["TestMySQLManagedSchemaLifecycle", "TestMySQLStageComputationLifecycle",
                                "TestMySQLManagedLinkLifecycleFencesWrites", "TestPostgreSQLManagedSchemaLifecycle"]:
            self.assertIn(case, required)
            self.assertIn(case, drill.selection("regression")[0])
            self.assertRegex(case.split("/")[0], pattern)

    def test_mapped_csv_requires_both_platforms_and_queued_receipts(self):
        required, flag, pattern = drill.selection("data-mapped-csv")
        self.assertEqual(flag, "-run")
        expected = ["TestCSVImportContinuationRejectsMappedLinks", "TestMySQLManagedCSVFields/mixed",
                    "TestPostgreSQLManagedCSVFields/mixed"]
        for driver in ("mysql", "postgresql"):
            for mode in ("dedicated", "column"):
                expected.append("TestPostgreSQLPlatformMappedCSVImport/"+driver+"/"+mode)
                root = "TestMySQLMappedCSVImport" if driver == "mysql" else "TestPostgresMappedCSVImport"
                expected.append(root+"/"+mode)
        for platform in ("MySQL", "PostgreSQL"):
            for case in ("ReconciliationDelay", "MissingMappedChunk"):
                expected.append("Test"+platform+"ManagedCSV"+case)
        for case in expected:
            self.assertIn(case, required)
            self.assertIn(case, drill.selection("regression")[0])
            self.assertRegex(case.split("/")[0], pattern)
        self.assertNotRegex("TestPostgreSQLPlatformMappedWrites", pattern)

    def test_mapped_platform_requires_both_sources_and_recovery(self):
        required, flag, pattern = drill.selection("data-mapped")
        self.assertEqual(flag, "-run")
        for driver in ("mysql", "postgresql"):
            for mode in ("dedicated", "column"):
                self.assertIn("TestPostgreSQLPlatformMappedWrites/"+driver+"/"+mode, required)
            self.assertIn("TestPostgreSQLMappedPublicationRecovery/"+driver, required)
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])

    def test_files_http_uses_session_and_opa_fixture(self):
        with patch.object(drill, "managed_workflow_http_suite") as suite:
            drill.run("data-files-http", None, None)
        suite.assert_called_once_with(["PropertyFiles"])

    def test_files_require_twenty_races_per_driver(self):
        with patch.object(drill, "lifecycle_repeat_suite") as suite:
            drill.run("data-files-repeat", None, None)
        suite.assert_called_once_with("data-files-repeat")
        self.assertEqual(len(set(drill.FILE_RACE_REPEAT)), 2)
        self.assertTrue(set(drill.FILE_RACE_REPEAT) <= set(drill.PROPERTY_FILES))
        status = "concurrent replacements returned HTTP 204 and 429, want one 204 and one 412"
        line = "property_files_race_test.go:89: "+status
        self.assertEqual(drill.routing_status(drill.FILE_RACE_REPEAT[0], line), status)
        self.assertIsNone(drill.routing_status(drill.FILE_RACE_REPEAT[0], line+" extra"))

    def test_files_cover_all_four_kinds_and_both_platforms(self):
        required, flag, pattern = drill.selection("data-files")
        self.assertEqual(flag, "-run")
        for driver in ("mysql", "postgresql"):
            for case in ("Authorization", "List", "Race", "Image"):
                self.assertIn("TestPlatformPropertyFile"+case+"/"+driver, required)
            for kind in ("image", "image-list"):
                self.assertIn("TestPlatformPropertyFileImage/"+driver+"/"+kind, required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])

    def test_retirement_requires_two_separate_dependency_scans_and_recovery(self):
        required, flag, pattern = drill.selection("data-retirement")
        self.assertEqual(flag, "-run")
        for phase in ("retire", "remove"):
            for case in ("SavedAfterPreview", "CSVRemainingChunks", "UnreadableCSVPlan", "CSVScanBudget"):
                self.assertIn("TestPostgreSQLRetirementImpact/"+phase+"/"+case, required)
        for name in ("Recovery", "Platform/MultipleColumns", "Impact/catalog", "Impact/markers"):
            self.assertIn("TestPostgreSQLRetirement"+name, required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])

    def test_approval_contention_requires_all_six_samples(self):
        with patch.object(drill, "lifecycle_repeat_suite") as suite:
            drill.run("data-approvals-repeat", None, None)
        suite.assert_called_once_with("data-approvals-repeat")
        self.assertEqual(len(set(drill.APPROVAL_REPEAT)), 6)
        self.assertTrue(set(drill.APPROVAL_REPEAT) <= set(drill.STAGE_APPROVALS))
        case = "TestPostgreSQLApprovalDelegationExpiryAtomicityAndReminder"
        line = "approval_delegation_mysql_test.go:172: conflicting delegation/decision returned 204 and 429"
        self.assertEqual(drill.routing_status(case, line), "conflicting delegation/decision returned 204 and 429")
        self.assertIsNone(drill.routing_status(case, line+" extra"))

    def test_approval_rounds_and_worker_are_required_on_both_platforms(self):
        required, flag, pattern = drill.selection("data-approvals")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("StageApprovalGroups/all_return", "StageApprovalGroups/any_approve",
                         "ApprovalDelegationExpiryAtomicityAndReminder", "ApprovalTransferReceiptsAndAudit",
                         "StageApprovalRechecksEarlierVotes", "AnyApprovalConcurrentDecisions",
                         "AutoApprovalReminderFailureStopAndDelegate", "AutoApprovalReminderAtomicFailureAndCompletedTask",
                         "LifecycleRoutingPrecisionDefaultAndRollback"):
                self.assertIn("Test"+driver+case, required)
            self.assertIn("Test"+driver+"LifecycleRoutingPrecisionDefaultAndRollback", drill.ROUTING_REPEAT)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])

    def test_routing_requires_every_branch_and_transaction_rechecks(self):
        required, flag, pattern = drill.selection("data-routing")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("Platform/ExactBoundary", "Platform/NullDefault", "Platform/OrderedMultiHop",
                         "Platform/ConcurrentTransitions", "Guards/LaterBranchUnreadable", "Guards/ReadRowFilter",
                         "Guards/ReadRevoked", "Guards/PatchRevokedAfterWrites", "Guards/Cycle", "Guards/TransactionRollback"):
                self.assertIn("Test"+driver+"LifecycleRouting"+case, required)
        self.assertIn("TestPostgreSQLLifecycleAdmission", required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])

    def test_lifecycle_requires_transitions_retries_and_notifications(self):
        required, flag, pattern = drill.selection("data-lifecycle")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for case in ("ManagedLifecycle/AuthorizationRollback", "LifecycleComputeRetry/ConcurrentActorRetry",
                         "LifecycleComputeRetry/RecordInputAndRechecks", "LifecycleNoticeDelivery/Batch/WindowAndLimit",
                         "LifecycleNoticeDelivery/Batch/ConcurrentClaims"):
                self.assertIn("Test"+driver+case, required)
        self.assertIn("TestPostgreSQLLifecycleAdmission", required)
        self.assertEqual(len(required), len(set(required)))
        for name in required:
            self.assertRegex(name.split("/")[0], pattern)
            self.assertIn(name, drill.selection("regression")[0])
        self.assertNotRegex("TestPostgreSQLLifecycleComputeWorker", pattern)

    def test_csv_worker_runs_on_both_platforms(self):
        required, flag, pattern = drill.selection("data-csv")
        self.assertEqual(flag, "-run")
        for driver in ("MySQL", "PostgreSQL"):
            for name in ("Imports", "Imports/ReplayAndProgress", "Imports/PauseResume", "Imports/RepairFailedChunk",
                         "Imports/SkipFailedRows", "Imports/CancelDuringCommit", "Imports/Expiry",
                         "Imports/SessionRevocation", "Imports/SessionRetry", "Links", "Links/plain", "Links/temporal",
                         "Fields", "Fields/plain", "Fields/linked", "Scope", "Repair", "Repair/EqualSize",
                         "Repair/PlainEmptyLinks", "Repair/Expired", "Worker", "Worker/ConcurrentQuota", "Worker/CorruptChunk", "Worker/Restart"):
                test = "Test"+driver+"ManagedCSV"+name
                self.assertIn(test, required)
                self.assertIn(test, drill.selection("regression")[0])
                self.assertRegex(test.split("/")[0], pattern)
        for test in ("TestCSVFieldReplacementBudget", "TestCSVFieldReplacementBudget/plain",
                     "TestCSVFieldReplacementBudget/linked", "TestMySQLManagedCSVReconciliationDelay",
                     "TestPostgreSQLManagedCSVCorruptPlan", "TestPostgreSQLManagedCSVTextRepair",
                     "TestPostgreSQLManagedCSVTextRepair/Insert", "TestPostgreSQLManagedCSVTextRepair/NewRowFilter",
                     "TestCSVRepairEqualSizePayload", "TestCSVRepairBudget", "TestCSVRepairBudget/Plain", "TestCSVRepairBudget/LegacyMapped",
                     "TestCSVRepairBudget/Linked", "TestCSVRepairBudget/Temporal",
                     "TestMySQLManagedCSVMissingMappedChunk",
                     "TestPostgreSQLManagedCSVCorruptPlan/NullChunk",
                     "TestPostgreSQLManagedCSVCorruptPlan/NumericOverflow",
                     "TestPostgreSQLManagedCSVCorruptPlan/EscapedNUL"):
            self.assertIn(test, required)
            self.assertRegex(test.split("/")[0], pattern)
            self.assertIn(test, drill.selection("regression")[0])
        self.assertEqual(len(required), len(set(required)))
        self.assertNotRegex("TestPostgresMappedCSVImport", pattern)

    def test_no_inherited_databases_models_or_flags(self):
        with patch.dict(os.environ, {"DATA_TEST_LIFECYCLE_NOTICE": "1", "DATA_TEST_LIFECYCLE_WORKER": "1", "DATA_TEST_CSV_WORKER": "1", "DATA_TEST_SNAPSHOT_WORKER": "1", "MYSQL_TEST_DSN": "old", "POSTGRES_SOURCE_TEST_DSN": "old",
                                     "POSTGRES_STORAGE_TEST_DSN": "existing", "DATA_POSTGRES_SOURCE_REGISTRY_TEST_DSN": "old",
                                     "DATA_POSTGRES_SAVED_TEST_DSN": "old", "DATA_POSTGRES_MANAGED_TEST_DSN": "old",
                                     "DATA_POSTGRES_READ_TEST_DSN": "old",
                                     "DATA_POSTGRES_WRITE_TEST_DSN": "old",
                                     "DATA_POSTGRES_RELATION_TEST_DSN": "old", "DATA_POSTGRES_READY_TEST_DSN": "old",
                                     "ONTOLOGY_TEST_KNOWLEDGE_API_KEY": "old", "PGHOST": "old",
                                     "IDENTITY_TEST_OPA_URL": "old", "GOFLAGS": "-short", "ONTOLOGY_TEST_CAPACITY_FANOUT": "16"}, clear=True):
            env = drill.isolated_environment({"MYSQL_TEST_DSN": "new"})
            self.assertEqual(env, {"MYSQL_TEST_DSN": "new", "GOWORK": "off", "GOMAXPROCS": "2"})

    def test_postgres_workflow_requires_all_phases_and_clean_databases(self):
        root = "TestPostgreSQLThreeServiceWorkflow"
        with patch.object(drill, "require_local") as require, patch.object(drill, "Database") as db, \
                patch.object(drill, "start_opa", return_value="http://127.0.0.1:45678"), \
                patch.dict(os.environ, {"ONTOLOGY_TEST_DATA_DSN": "unrelated",
                                        "ONTOLOGY_TEST_ALLPG_METADATA_DSN": "unrelated"}), \
                patch.object(drill.subprocess, "run") as run, redirect_stdout(StringIO()):
            db.return_value.dsn.side_effect = lambda name: "local/"+name
            run.return_value.returncode = 0
            run.return_value.stdout = '{"Test":"'+root+'","Action":"pass","Elapsed":0.1}'
            with self.assertRaises(RuntimeError) as failure:
                drill.run("postgres-workflow", None, None)
            for phase in ("PublishRollbackAndQueue", "ResumeQueuedJob", "ReopenAndReplay"):
                self.assertIn(root+"/"+phase, str(failure.exception))
            require.assert_called_once_with([drill.POSTGRES, drill.OPA])
            db.return_value.setup.assert_called_once_with(["allpg_metadata", "allpg_data", "allpg_execution"])
            env = run.call_args.kwargs["env"]
            self.assertNotIn("ONTOLOGY_TEST_DATA_DSN", env)
            for service in ("metadata", "data", "execution"):
                self.assertEqual(env["ONTOLOGY_TEST_ALLPG_"+service.upper()+"_DSN"], "local/allpg_"+service)
            self.assertEqual(env["ONTOLOGY_TEST_OPA_URL"], "http://127.0.0.1:45678")
            self.assertIn("^"+root+"$", run.call_args.args[0])

    def test_identity_requires_both_backends_and_nested_cases(self):
        for name in ("RegistrationSharedCapacityAndExpiry", "UserGroupDirectoryBudgets/memberships",
                     "IdentityLifecycle/concurrent_administrator_removal_retains_one_effective_administrator"):
            self.assertIn(name, drill.IDENTITY_CASES)
        with patch.object(drill, "require_local"), patch.object(drill, "Database"), \
                patch.object(drill, "start_opa", return_value="http://127.0.0.1:1"), \
                patch.object(drill.subprocess, "run") as run, redirect_stdout(StringIO()):
            run.return_value.returncode = 0
            run.return_value.stdout = ""
            with self.assertRaises(RuntimeError) as result:
                drill.identity_suite()
            for prefix in ("TestMySQL", "TestPostgreSQL"):
                self.assertIn(prefix+"RegistrationSharedCapacityAndExpiry", str(result.exception))
                self.assertIn(prefix+"UserGroupDirectoryBudgets/groups", str(result.exception))

    def test_metadata_requirements_include_failure_recovery_and_locks(self):
        self.assertEqual(len(drill.METADATA_CASES), len(set(drill.METADATA_CASES)))
        for case in ("SchemaReparentAuthorityAndOriginalRecovery",
                     "SchemaFamilyPublication/audit_failure_rolls_back_every_member",
                     "SchemaFamilyPublication/concurrent_retries_keep_one_intent_and_audit",
                     "LinkMappingLifecycleAndIsolation/draft_move_protects_destination_group",
                     "PythonPublicationAndActionBinding/enum_admission_rejects_locked_rows"):
            self.assertIn(case, drill.METADATA_CASES)
            self.assertIn(case.split("/")[0], drill.METADATA_CASES)

    def test_data_catalogs_reject_index_direction_and_missing_foreign_keys(self):
        tables = "\n".join(f"af_data_t{i}" for i in range(34))
        keys = "\n".join(f"af_data_fk{i}" for i in range(7))
        good = [tables, "af_data_t.id:NO", "af_data_t.flag", "af_data_t:i:id:A", keys]
        for position, bad in ((0, tables+"\naf_data_extra"), (1, "af_data_t.id:YES"),
                              (2, "af_data_t.other"), (3, "af_data_t:i:id:D"), (4, "af_data_fk0")):
            changed = good.copy()
            changed[position] = bad
            with patch.object(drill, "Database") as database, redirect_stdout(StringIO()):
                mysql, pg = database(), database.return_value.pg
                mysql.sql.side_effect = good
                pg.sql.side_effect = changed
                with self.assertRaisesRegex(RuntimeError, "Data catalog"):
                    drill.compare_data_catalogs(mysql, pg)

    def test_data_migration_requires_binary_and_history_boundaries(self):
        cases = drill.DATA_MIGRATION_CASES
        self.assertIn("TestPostgreSQLDataCore/property_file_list_and_binary_boundaries", cases)
        self.assertIn("TestPostgreSQLDataRecords/unsigned_history_ordinal", cases)
        self.assertEqual(len(cases), len(set(cases)))

    def test_storage_suite_requires_interruption_recovery(self):
        required = drill.POSTGRES_STORAGE
        self.assertIn("TestPostgreSQLDynamicResultTypes", required)
        interrupted = "TestPostgreSQLMigrations/cancel_blocked_ddl_and_resume"
        self.assertIn(interrupted, required)
        events = [{"Action": "pass", "Test": name, "Elapsed": 0.01} for name in required if name != interrupted]
        with redirect_stdout(StringIO()), self.assertRaisesRegex(RuntimeError, interrupted):
            drill.verify(events, required, False)

    def test_docker_context_overrides_local_host(self):
        with patch.dict(os.environ, {"DOCKER_HOST": "unix:///var/run/docker.sock", "DOCKER_CONTEXT": "other"}), \
                patch.object(drill, "docker", return_value="ssh://remote") as docker:
            with self.assertRaises(RuntimeError):
                drill.require_local([drill.MYSQL])
            docker.assert_called_once_with("context", "inspect", "--format", "{{.Endpoints.docker.Host}}")

    def test_non_loopback_binding_cleans_up_only_owned_container(self):
        owned = "a"*64
        with patch.object(drill, "docker", side_effect=[owned, "0.0.0.0:3306", ""]) as docker:
            with self.assertRaises(RuntimeError), ExitStack() as cleanup:
                drill.Database(cleanup, drill.MYSQL)
            self.assertEqual(docker.call_args_list[-1], call("rm", "-f", "-v", owned))

    def test_fixed_path_timeout_cannot_pass_as_full_measurement(self):
        with redirect_stdout(StringIO()), self.assertRaisesRegex(RuntimeError, "TestData/fixed_path"):
            drill.verify([{"Action": "output", "Test": "TestData",
                           "Output": "capacity_mysql_test.go:234: fixed path exceeded request budget after 5s"},
                          {"Action": "pass", "Test": "TestData", "Elapsed": 5}], ["TestData"], True)

    def test_cascade_timing_outputs_only_expected_counts_and_elapsed_time(self):
        metric = "batch_create objects=49 links=49 elapsed_ms=740.057"
        for test in ("TestMySQLCascadeBatchRecoveryAndRollback", "TestMySQLManagedCascade/BatchRecovery",
                     "TestPostgreSQLManagedCascade/BatchRecovery", "TestUnrelated"):
            output = StringIO()
            with redirect_stdout(output):
                drill.verify([{"Action": "output", "Test": test, "Output": "cascade_test.go:1: "+line}
                              for line in (metric, metric+" private value", metric.replace("49", "48"))] +
                             [{"Action": "pass", "Test": test, "Elapsed": 1.25}], [test], False)
            self.assertEqual(output.getvalue().count(metric), int(test != "TestUnrelated"))
            self.assertNotIn("private value", output.getvalue())
            self.assertNotIn("objects=48", output.getvalue())

    def test_worker_metric_requires_only_numeric_output(self):
        test = "TestExecution/SplitExecutionProcesses/MultiWorkerQueue"
        metric = ("jobs=32 limited=1 worker_claims=[17 15] queue_P95_ms=1100 "
                  "queue_P99_ms=1160 drain_s=1.25 jobs_per_s=25.60")
        output = StringIO()
        with redirect_stdout(output):
            drill.verify([{"Action": "output", "Test": test, "Output": "queue_test.go:1: "+line}
                          for line in (metric, metric+" private input")] +
                         [{"Action": "pass", "Test": test, "Elapsed": 1.25}], [test], False)
        self.assertEqual(output.getvalue().count(metric), 1)
        self.assertNotIn("private input", output.getvalue())

    def test_metric_output_does_not_copy_raw_response(self):
        output = StringIO()
        with redirect_stdout(output):
            drill.verify([{"Action": "output", "Test": "TestData", "Output": "data_test.go:1: private input"},
                          {"Action": "pass", "Test": "TestData", "Elapsed": 0.1}], ["TestData"], True)
        self.assertNotIn("private input", output.getvalue())


if __name__ == "__main__":
    unittest.main()
