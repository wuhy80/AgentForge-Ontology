"""Run Metadata, Data, Execution and storage checks in disposable local Docker databases."""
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
import tempfile

ROOT = Path(__file__).resolve().parents[1]
MYSQL = "mysql:26.7.0"
POSTGRES = "postgres:17-alpine"
OPA = "openpolicyagent/opa:1.21.2-static"

# Require each backend-specific subtest too. Go may pass the parent when all
# of its children skipped because a fixture variable was missing.
SOURCES = """
TestSourceCloudPostgresTLS
TestMappedDataQualityEnforcesWrites/postgresql
TestMappedDataQualityExactDuplicatesAndPages/mysql/int64
TestMappedDataQualityExactDuplicatesAndPages/mysql/uuid
TestMappedDataQualityExactDuplicatesAndPages/postgresql/int64
TestMappedDataQualityExactDuplicatesAndPages/postgresql/uuid
TestMappedEnumReadQueryAndContinuation/postgresql
TestMappedForwardPublicationAndInterruptedMultiTableResume/mysql_to_postgresql
TestMappedImportMatchExactIdentity/mysql
TestMappedImportMatchExactIdentity/postgresql
TestMappedSourceIntegration/mysql_to_postgresql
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

SOURCE_REGISTRY = """
TestMySQLSourceConfigurationLifecycleIsolationAndBoundEndpoint
TestPostgreSQLSourceConfigurationLifecycleIsolationAndBoundEndpoint
TestMySQLSourceRegistryLimits
TestPostgreSQLSourceRegistryLimits
TestMySQLSourceRegistryLimits/concurrent_tenant_quota
TestMySQLSourceRegistryLimits/schema_binding
TestMySQLSourceRegistryLimits/link_binding
TestPostgreSQLSourceRegistryLimits/concurrent_tenant_quota
TestPostgreSQLSourceRegistryLimits/schema_binding
TestPostgreSQLSourceRegistryLimits/link_binding
TestSourceHTTPConnectionAndCatalogRealDrivers/mysql
TestSourceHTTPConnectionAndCatalogRealDrivers/postgresql
TestPostgreSQLSourceHTTPConnectionAndCatalogRealDrivers/mysql
TestPostgreSQLSourceHTTPConnectionAndCatalogRealDrivers/postgresql
""".split()
MAPPED_LINKS = [name+suffix for name in (
    "TestMappedLinksExecuteDatabaseJoinsAndPermissions", "TestPostgreSQLPlatformMappedLinks", "TestPostgreSQLMappedLinkLifecycle")
    for suffix in ("", "/mysql", "/postgresql")]
CROSS_LINKS = ["TestMySQLCrossSourceLinkNavigation", "TestPostgreSQLCrossSourceLinkNavigation",
               "TestPostgreSQLCrossSourceLinkLifecycle", "TestPostgreSQLCrossSourceLinkLifecycle/mysql_edges",
               "TestPostgreSQLCrossSourceLinkLifecycle/postgres_edges"]
CROSS_LINKS += [name+suffix for name in ("TestCrossSourceNavigationKeyTypes", "TestPostgreSQLCrossSourceNavigationKeyTypes")
                for suffix in ("", "/mysql_edges", "/postgres_edges", "/two_mysql_uuid", "/two_postgres_uuid")]
MAPPED_FULLTEXT = ["TestMappedFulltextSearchDispatch", "TestFulltextSessionRestoreFailureDiscardsConnection"]
MAPPED_FULLTEXT += ["TestForwardFulltextTwoConnectionPool"+suffix for suffix in
                    ("", "/mysql/no_gate", "/mysql/initialized", "/postgresql/no_gate", "/postgresql/initialized")]
for platform in ("MySQL", "PostgreSQL"):
    MAPPED_FULLTEXT.append("Test"+platform+"MappedFulltextReadOnlyAndMixedPagination")
    MAPPED_FULLTEXT += ["Test"+platform+"ForwardFulltext"+case for case in (
        "CreationCRUDAndAuthorization", "AppendPreparedFailureAndResume", "WrongTypeParserAndLockRejected",
        "AppendDrainsSourceTransactions", "RestoresSourceSession", "RejectsStaleSourceSignature",
        "PartialDDLOnlyResumesOriginalOperation")]
    MAPPED_FULLTEXT += ["Test"+platform+"ForwardFulltextRejectsPreexistingTargetBeforeAdmission"+suffix
                        for suffix in ("", "/first-publication", "/initialized", "/without-source-gate")]
    MAPPED_FULLTEXT += [("Test" if platform == "MySQL" else "TestPostgreSQL")+"ForwardFulltextStorageRequirements"+suffix
                        for suffix in ("", "/mapping_scope", "/wrong_ngram", "/postgresql")]
SOURCES = sorted(set(SOURCES + SOURCE_REGISTRY + MAPPED_LINKS + CROSS_LINKS + MAPPED_FULLTEXT))

SAVED_STORES = ["Test"+driver+case
                for driver in ("MySQL", "PostgreSQL")
                for case in (
                    "SavedQueryStore", "SavedQueryStore/private_templates_and_preconditions",
                    "SavedQueryStore/filtered_pages_and_batch_replacement",
                    "SavedQueryStore/group_sharing_and_current_permissions",
                    "SavedQueryStore/concurrent_per-owner_quota",
                    "SavedQueryImpactStore", "SavedSnapshotStore", "SavedSnapshotStore/worker_lease_takeover",
                    *("SavedQueryImpactStore/"+path for path in (
                        "from", "relation", "neighbor", "node", "join", "enum",
                        "source", "field", "value", "prefix", "absent", "admission_lock")),
                )]

MANAGED_TABLES = ["TestPostgreSQLManaged"+case for case in (
    "SchemaDDL", "LinkDDL", "LinkTables", "DDLRejectsUnsupportedDefinitions", "Catalog", "Recovery",
    *(suite+"/"+cardinality+"/"+mode for suite in ("LinkDDL", "LinkTables")
      for cardinality in ("1:1", "1:N", "N:1", "N:M") for mode in ("plain", "ordered", "temporal", "context")),
    "Publication", "Publication/constraints", "Catalog/FK_delete_rule", "Catalog/extra_index",
)]

MANAGED_ADDITIONS = ["TestPostgreSQLManagedAddition", "TestPGAdditionDuplicateQuery", "TestPreflightPGAddition"]
MANAGED_ADDITIONS += ["TestPostgreSQLAdditionPlan"+case for case in (
    "Defaults", "Copy", "Indexes", "Virtual", "Rejections")]
MANAGED_ADDITIONS += ["TestPostgreSQLAdditionPlanRejections/"+case for case in ("retireExisting", "copyAndRetire")]
MANAGED_ADDITIONS += ["TestPostgreSQLManagedAdditionRecovery"+case for case in (
    "", "/NewTableRejectsCopy", "/DriftAndNameConflict", "/GateRollback", "/ConcurrentResume")]

MANAGED_ALTERATIONS = ["TestPostgreSQLAlterationPlan"+case for case in (
    "Widening", "Rebound", "Combined", "Rejections")]
MANAGED_ALTERATIONS += ["TestPostgreSQLManagedAlteration"+case for case in (
    "", "/StringToText", "/StringToLongtext", "/TextToLongtext", "/DecimalPrecision", "/RebindIndexes", "/Combined",
    "Impact", "Impact/SavedAfterPreview", "Impact/CSVRemainingChunks", "Impact/UnreadableCSVPlan", "Impact/CSVScanBudget",
    "Recovery", "Recovery/WidenAndRebind", "Recovery/TextToLongtextOnly", "Recovery/RebindOnly")]

SEMANTIC = [
    "TestSemanticEligibility", "TestSemanticQueryContextFieldJSON", "TestSemanticModelConfigurationAndStrictResponses",
    "TestSemanticChunksAndHybridRanking", "TestKnowledgeAnswerRequiresKnownCurrentCitations",
    "TestMySQLSemanticCurrentIndexAuthorizationAndKnowledge", "TestMySQLSemanticDimensionAcrossBatchesAndCache",
    "TestMySQLSemanticCompleteDomainBudgetsBeforeModel", "TestMySQLSemanticQueryContextEligibility",
    "TestPostgreSQLSemanticSearchHybridAndKnowledge",
    "TestPostgreSQLSemanticCacheUpdateAndPruning",
    "TestPostgreSQLSemanticRebuildAndRevocation",
    "TestPostgreSQLSemanticUnconfigured",
    "TestPostgreSQLSemanticModelFailure",
    "TestPostgreSQLSemanticRejectsExternalStorage",
    "TestPostgreSQLSemanticMissingIndex",
    "TestPostgreSQLSemanticDimensionAcrossBatchesAndCache",
    "TestPostgreSQLSemanticCompleteDomainBudgets",
    "TestPostgreSQLSemanticCompleteDomainBudgets/rows",
    "TestPostgreSQLSemanticCompleteDomainBudgets/chunks",
    "TestPostgreSQLSemanticCompleteDomainBudgets/bytes",
]

FULLTEXT = ["TestSearchTokensAndFragments", "TestFulltextRebuildRequestGuards",
            "TestMySQLFulltextPublicationSearchAndAuthorization", "TestMySQLFulltextRebuildAndResume",
            "TestPostgreSQLManagedIndexKeys", "TestPostgreSQLAdditionPlanFulltextReplay"]
FULLTEXT += ["TestPostgreSQLFulltext"+case for case in (
    "PublicationSearchAndAuthorization", "TermsAndPagination", "LockConflict", "RebuildAndRollback", "Bigrams", "Discovery", "IndexDrift",
    "IndexDrift/missing", "IndexDrift/btree", "IndexDrift/wrong_field", "IndexDrift/wrong_expression")]

RUNTIME_READS = ["TestInstancePathPlatforms", "TestMySQLManagedLinkNeighborhood"] + ["TestPostgreSQL"+case for case in (
    "InternalCurrentRecord",
    "InternalObjectValue",
    "NeighborhoodAuthorization",
    "NeighborhoodContextAndRowFilters",
    "NeighborhoodSharedEdgeBudget",
    "NeighborhoodTraversal",
    "NeighborhoodValidation",
    "RelationCalculationMultiHop",
    "RelationCalculationNumericErrors",
    "RelationCalculationPermissionsAndGates",
    "RelationCalculationReads",
    "RelationCalculationReverseTemporalCursor",
    "RelationCalculationSharedBudget",
    "RuntimeFormGate",
    "RuntimeSearchGuards",
    "StorageMappingAuthorization",
    "StorageMappingCatalog",
    "StorageMappingTableIdentity",
)]
SUBTYPE_QUERIES = ["Test"+driver+"Subtype"+scenario
                   for driver in ("MySQL", "PostgreSQL")
                   for scenario in ("GlobalOrderingPaginationAndAggregate", "PermissionsFamilyChangesAndAbstractWrites",
                                    "InheritedCalculationFilterAndSort", "NullSortAndPerTypeRows")]
FAMILY_CHANGES = ["TestPostgreSQLSchemaFamily"+case for case in (
    "AbstractDrainsWriterAndRechecksInstances",
    "AbstractRoundTripAndPendingImports",
    "AdditionAndRecovery",
    "AlterationAndIndexSwitch",
    "AlterationDependenciesAndBudget",
    "AlterationGrandchildFormula",
    "CopyUniqueConflict",
    "CopyValuesAndETags",
    "IndexOnlyGrandchildUniqueConflict",
    "LogicalTextWidening",
    "MetadataNamesAndVirtualFormula",
    "RemovalHistory",
    "ReparentNewParentUniqueConflict",
    "ReparentValuesAndAncestorReservations",
    "RetirementAndRemoval",
)]
INHERITANCE = SUBTYPE_QUERIES + FAMILY_CHANGES + [
    "TestPostgreSQLManagedInheritanceDDL", "TestPostgreSQLManagedInheritancePublication",
    "TestDataPlatformCapabilities/mysql", "TestDataPlatformCapabilities/postgresql",
    "TestPostgreSQLSubtypeEmptyAggregate",
]

PLATFORM_QUALITY = ["Test"+driver+"DataQuality"+scenario
                    for driver in ("MySQL", "PostgreSQL")
                    for scenario in ("ScopePrecisionAndCorrection", "HiddenRulesRowsAndCursor",
                                     "EnforcementRollbackReplayAndDelete", "RechecksAuthorization")]
PLATFORM_QUALITY += ["TestPostgreSQLMappedDataQuality/"+driver+"/"+mode
                     for driver in ("mysql", "postgresql") for mode in ("dedicated", "column")]
PLATFORM_QUALITY += ["TestDataQualityBudgetCountsValidScannedRows", "TestDataQualityCursorBindsRulesAndAuthority",
                     "TestMappedDataQualityEnforcesWrites/mysql"]
QUALITY_CONTROL = [case for case in SOURCES if case.startswith("TestMappedDataQuality")]

PLATFORM_CAPABILITIES = ["TestPostgreSQLDataReadiness", "TestDataPlatformCapabilities/mysql",
                         "TestDataPlatformCapabilities/postgresql"]

DEFINITION_LIFECYCLE = ["TestMySQLManagedSchemaLifecycle", "TestMySQLStageComputationLifecycle",
                        "TestMySQLManagedLinkLifecycleFencesWrites", "TestPostgreSQLManagedSchemaLifecycle",
                        "TestPostgreSQLManagedLinkLifecycle/Link", "TestPostgreSQLManagedLinkLifecycle/Composition",
                        "TestPostgreSQLManagedLinkLifecycle/EndpointDelivery"]
DEFINITION_LIFECYCLE += ["TestPostgreSQLMappedSchemaLifecycle/"+driver+"/"+mode
                         for driver in ("mysql", "postgresql") for mode in ("dedicated", "column")]

MAPPED_CSV = ["TestPostgreSQLPlatformMappedCSVImport/"+driver+"/"+mode
              for driver in ("mysql", "postgresql") for mode in ("dedicated", "column")]
MAPPED_CSV += ["TestMySQLMappedCSVImport/"+mode for mode in ("dedicated", "column")]
MAPPED_CSV += ["TestPostgreSQLManagedCSVReconciliationDelay", "TestPostgreSQLManagedCSVMissingMappedChunk",
               "TestCSVImportContinuationRejectsMappedLinks", "TestMySQLManagedCSVFields/mixed",
               "TestPostgreSQLManagedCSVFields/mixed"]
MAPPED_CSV_CONTROL = ["TestPostgresMappedCSVImport/"+mode for mode in ("dedicated", "column")]
MAPPED_CSV_CONTROL += ["TestMySQLManagedCSVReconciliationDelay", "TestMySQLManagedCSVMissingMappedChunk"]

MAPPED_PROJECTION = ["Test"+platform+"Mapped"+case+"/mysql_to_"+driver
                     for platform in ("", "PostgreSQL")
                     for case in ("SourceIntegration", "ForwardPublicationAndInterruptedMultiTableResume")
                     for driver in ("mysql", "postgresql")]
MAPPED_PROJECTION += ["Test"+platform+"MappedPreflightRejectsBeforeClosingAdmission/"+case
                      for platform in ("", "PostgreSQL")
                      for case in ("missing_table", "missing_source", "source_drift",
                                   "source_disabled", "unmanaged_forward_table")]

MAPPED_PROJECTION += ["TestPostgreSQLMappedProjectionLimits"]
MAPPED_PROJECTION += ["TestPostgreSQLMappedStepOwnership/"+case
                      for case in ("mysql_to_mysql", "mysql_to_postgresql", "mysql", "postgresql")]
MAPPED_PROJECTION += ["TestPostgreSQLMappedStepValidation/"+case
                      for case in ("complete", "recover", "pending", "missing", "foreign", "wrong-key", "extra", "blocked")]

MAPPED_COMMAND = ["TestPostgreSQLMappedWriteCommand/"+driver+"/"+mode
                  for driver in ("mysql", "postgresql") for mode in ("dedicated", "column")]
MAPPED_PLATFORM = ["TestPostgreSQLPlatformMappedWrites/"+driver+"/"+mode
                   for driver in ("mysql", "postgresql") for mode in ("dedicated", "column")]
MAPPED_PLATFORM += ["TestPostgreSQLMappedPublicationRecovery/"+driver for driver in ("mysql","postgresql")]
MAPPED_PLATFORM += ["TestMySQLMappedWritesAndSourcePublication"]

PROPERTY_FILES = ["TestFilePropertyRequiresDedicatedWrite", "TestParsePropertyFileList",
                  "TestMySQLPropertyFileUsesPatchAuthorization", "TestMySQLDataQualityFileWritesUseEnforcement"]
PROPERTY_FILES += ["TestPlatformPropertyFile"+case+"/"+driver+suffix
                   for driver in ("mysql", "postgresql")
                   for case in ("Authorization", "List", "Race", "Image")
                   for suffix in (("", "/image", "/image-list") if case == "Image" else ("",))]

MANAGED_RETIREMENT = ["TestPostgreSQLRetirement"+case for case in (
    "Plan", "Plan/retire", "Plan/multipleColumns", "Plan/firstRemoval",
    "Platform", "Platform/SingleColumn", "Platform/MultipleColumns", "Recovery",
    "Impact", "Impact/catalog", "Impact/statistics", "Impact/markers", "Plan/restoreDuringAddition")]
MANAGED_RETIREMENT += ["TestPostgreSQLRetirementImpact/"+phase+"/"+case for phase in ("retire", "remove")
                       for case in ("SavedAfterPreview", "CSVRemainingChunks", "UnreadableCSVPlan", "CSVScanBudget")]

LIFECYCLE_COMPUTE = ["Test"+driver+"LifecycleCompute"+case
                     for driver in ("MySQL", "PostgreSQL")
                     for case in ("Enqueue", "Enqueue/RecordCreated", "Enqueue/RecordUpdated",
                                  "Enqueue/LinkCreated", "Enqueue/LinkDeleted", "Enqueue/MissingSession",
                                  "Enqueue/Rollback", "Delivery", "Delivery/InvalidEventsDoNotBlockOtherTenant",
                                  "Delivery/UnconfirmedReceipt", "Delivery/DeliveryExpired", "Delivery/QueuedRunningSucceeded",
                                  "Delivery/FailureRetainsFingerprint", "Delivery/InvalidFailureCodes", "Delivery/AdmissionRejected",
                                  "Worker", "Worker/CancelAndRestart", "Worker/SlowDeliveryYieldsToNextTenant",
                                  "Worker/LateReceiptRevision")]
LIFECYCLE_COMPUTE += ["TestMySQL"+case for case in (
    "MutationComputationsFollowCommittedStage", "RecordLifecycleTransitions",
    "RecordLifecycleOutboxFailureRollsBackTransition", "DamagedLifecycleEventsDoNotBlockOtherTenants",
    "UnconfirmedLifecycleReceipts", "SlowLifecycleDeliveryYieldsToNextTenant", "LifecycleComputeWorkerCancelAndRestart")]

RECORD_LIFECYCLE = ["Test"+driver+case for driver in ("MySQL", "PostgreSQL") for case in (
    "ManagedLifecycle", "ManagedLifecycle/MutationAndTransitions", "ManagedLifecycle/AuthorizationRollback",
    "ManagedLifecycle/LegacyRecord", "LifecycleNoticeDelivery", "LifecycleNoticeDelivery/RecipientsAndVisibility",
    "LifecycleNoticeDelivery/SavepointAndManualRetry", "LifecycleNoticeDelivery/BudgetAndStatementRollback",
    "LifecycleNoticeDelivery/Batch", "LifecycleNoticeDelivery/Batch/WindowAndLimit", "LifecycleNoticeDelivery/Batch/ConcurrentClaims",
    "LifecycleComputeRetry", "LifecycleComputeRetry/ConcurrentActorRetry", "LifecycleComputeRetry/AdministratorAndSession",
    "LifecycleComputeRetry/RowAccessAndRollback", "LifecycleComputeRetry/IneligibleAndExpired",
    "LifecycleComputeRetry/LinkScopeAndGate", "LifecycleComputeRetry/RecordInputAndRechecks")]
RECORD_LIFECYCLE += ["TestPostgreSQLLifecycleAdmission", "TestPostgreSQLLifecycleAdmission/approval",
                     "TestPostgreSQLLifecycleAdmission/routing",
                     "TestPostgreSQLManagedMutationGuards/reject/stageApproval",
                     "TestPostgreSQLManagedMutationGuards/reject/stageRouting"]

LIFECYCLE_ROUTING = ["Test"+driver+"LifecycleRouting"+case for driver in ("MySQL", "PostgreSQL") for case in (
    "Platform", "Platform/ExactBoundary", "Platform/NestedInAboveBoundary", "Platform/NestedMiss",
    "Platform/NullDefault", "Platform/OrderedMultiHop", "Platform/ConcurrentTransitions",
    "Guards", "Guards/LaterBranchUnreadable", "Guards/ReadRowFilter", "Guards/ReadRevoked",
    "Guards/ReadFieldsChanged", "Guards/PatchRevokedAfterWrites", "Guards/Cycle", "Guards/TransactionRollback")]
LIFECYCLE_ROUTING += ["TestMySQLLifecycleRoutingOrderedMultiHopAndCycle"]
ROUTING_ADMISSION = ["TestPostgreSQLLifecycleAdmission", "TestPostgreSQLManagedMutationGuards"]

STAGE_APPROVALS = ["Test"+driver+case for driver in ("MySQL", "PostgreSQL") for case in (
    "ApprovalDelegationVotesAndRevocation", "ApprovalDelegationExpiryAtomicityAndReminder",
    "StageApprovalGroups", "StageApprovalGroups/any_approve", "StageApprovalGroups/any_return",
    "StageApprovalGroups/all_approve", "StageApprovalGroups/all_return",
    "StageApprovalRechecksEarlierVotes", "AnyApprovalConcurrentDecisions", "ApprovalTransferReceiptsAndAudit",
    "ApprovalReminderReceiptCooldownAndPermissions", "FixedStageApprovalReminder",
    "AutoApprovalReminderConcurrentLimitAndFrozenPlan", "AutoApprovalReminderFailureStopAndDelegate",
    "AutoApprovalReminderAnySignFinishesRemainingJobs", "AutoApprovalReminderAtomicFailureAndCompletedTask")]
STAGE_APPROVALS += ["TestMySQLStageApprovalMovesRecord", "TestMySQLRecordLifecycleRetriesDuringApproval"]
APPROVAL_ROUTES = ["Test"+driver+"LifecycleRoutingPrecisionDefaultAndRollback" for driver in ("MySQL", "PostgreSQL")]
LIFECYCLE_ROUTING += APPROVAL_ROUTES

SNAPSHOT_WORKERS = ["Test"+driver+"ManagedSnapshot"+case
                    for driver in ("MySQL", "PostgreSQL")
                    for case in ("Worker", "Queue", "Queue/SkipLocked", "Queue/LockedExpiry", "Queue/BoundedPurge", "Queue/CorruptParameters")]

CSV_WORKERS = ["Test"+driver+"ManagedCSV"+case
               for driver in ("MySQL", "PostgreSQL")
               for case in ("Imports", "Imports/ReplayAndProgress", "Imports/PauseResume", "Imports/RepairFailedChunk",
                            "Imports/SkipFailedRows", "Imports/CancelDuringCommit", "Imports/Expiry",
                            "Imports/SessionRevocation", "Imports/SessionRetry", "Links", "Links/plain", "Links/temporal",
                            "Fields", "Fields/plain", "Fields/linked", "Scope", "Repair", "Repair/EqualSize",
                            "Repair/PlainEmptyLinks", "Repair/Expired", "Worker", "Worker/ConcurrentQuota", "Worker/CorruptChunk", "Worker/Restart")]

CSV_WORKERS += ["TestCSVFieldReplacementBudget", "TestCSVFieldReplacementBudget/plain",
                "TestCSVFieldReplacementBudget/linked", "TestMySQLManagedCSVReconciliationDelay",
                "TestPostgreSQLManagedCSVCorruptPlan", "TestPostgreSQLManagedCSVTextRepair",
                "TestPostgreSQLManagedCSVTextRepair/Insert", "TestPostgreSQLManagedCSVTextRepair/NewRowFilter",
                "TestCSVRepairEqualSizePayload", "TestCSVRepairBudget", "TestCSVRepairBudget/Plain", "TestCSVRepairBudget/LegacyMapped",
                "TestCSVRepairBudget/Linked", "TestCSVRepairBudget/Temporal",
                "TestMySQLManagedCSVMissingMappedChunk",
                "TestPostgreSQLManagedCSVCorruptPlan/NullChunk",
                "TestPostgreSQLManagedCSVCorruptPlan/NumericOverflow",
                "TestPostgreSQLManagedCSVCorruptPlan/EscapedNUL"]

RECORD_COLLABORATION = ["Test"+driver+"Managed"+case
                        for driver in ("MySQL", "PostgreSQL")
                        for case in ("Comments", "Comments/ThreadAndDelete", "Comments/Authorization",
                                     "Comments/Pagination", "RecordNotifications", "RecordApprovals",
                                     "RecordApprovals/SubmitReturnApprove", "RecordApprovals/ConcurrentDecision",
                                     "RecordApprovals/RowAccessAndRollback", "RecordApprovals/TenantIsolation")]
RECORD_COLLABORATION += ["TestPostgreSQLManagedComments/Validation",
                         "TestPostgreSQLManagedRecordApprovals/PostgreSQLGuards"]

MANAGED_READS = ["Test"+driver+"Managed"+case
                 for driver in ("MySQL", "PostgreSQL")
                 for case in ("QueryReads", "QueryReads/detail_and_projection", "QueryReads/predicates",
                              "QueryReads/decimal_asc", "QueryReads/decimal_desc", "QueryReads/timestamp_asc",
                              "QueryReads/column_permissions", "QueryReads/revoked_cursor",
                              *("QueryReads/predicates/"+name for name in ("literal_prefix", "decimal_equal",
                                "decimal_greater", "timezone_offset", "microsecond_boundary", "boolean")),
                              "SavedReads", "AggregateReads", "AggregateReads/group_pages",
                              "AggregateReads/precision_and_extrema", "AggregateReads/filter_and_empty_input",
                              "AggregateReads/authorization", "AggregateReads/unsupported_types_and_limits",
                              "AggregateReads/numeric_range")] + ["TestPostgreSQLManagedQueryReads/non_finite"]

MANAGED_WRITES = ["Test"+driver+"Managed"+case
                  for driver in ("MySQL", "PostgreSQL")
                  for case in ("Mutations", "HistoryReads", "HistoryRestore", "MutationLimits", "WriteMentions",
                               "MutationLimits/foreign_key", "MutationLimits/unsigned_history",
                               "Mutations/single_etag_history", "Mutations/unique_upsert",
                               "Mutations/bulk_writes", "Mutations/atomic_rollback", "Mutations/concurrent_create_replay",
                               "Mutations/row_authorization_quality", "Mutations/tenant_isolation")]
MANAGED_WRITES += ["TestPostgreSQLManagedMutationGuards"]
MANAGED_WRITES += ["TestPostgreSQLManagedMutationConditions"+case
                   for case in ("", "/exact_string", "/case", "/trailing_space", "/text_null", "/long_text",
                                "/boolean_false", "/boolean_true", "/bigint", "/adjacent_bigint", "/decimal_scale",
                                "/adjacent_decimal", "/UTC_instant", "/adjacent_microsecond", "/normalized_UUID")]

MANAGED_RELATIONS = ["Test"+driver+"Managed"+case
                     for driver in ("MySQL", "PostgreSQL")
                     for case in ("ContextReads", "RelationIsolation", "RelationReads", "RelationReads/ViaDirectionsAndCursor",
                                  "RelationReads/VisibleNeighborsAndCursor", "RelationReads/LinkFactsAndFieldGrants",
                                  "RelationReads/TemporalBoundaries", "RowReads", "RowReads/inner_filter_projection",
                                  "RowReads/reverse_and_two_hops", "RowReads/left_null_pagination",
                                  "RowReads/aggregate_and_group_pages", "RowReads/budget_and_invalid_plan",
                                  "RowReads/authorization_and_revocation", "RowReads/edge_properties",
                                  "RowReads/temporal_boundaries")]
MANAGED_RELATIONS += ["TestPostgreSQLManagedRelationNumericRange"]

MANAGED_EDGES = ["Test"+driver+"ManagedLink"+case
                 for driver in ("MySQL", "PostgreSQL")
                 for case in ("Mutations", "Mutations/CreateDeleteAndEndpoints", "Mutations/ReplaceValuesAndGrants",
                              "Mutations/ConcurrentETag", "Mutations/ContextDAG",
                              *("Mutations/Cardinality/"+name for name in ("N:M", "1:N", "N:1", "1:1")),
                              "Order", "Order/MembershipAndPagination", "Order/RebalanceAndScope", "Order/Authorization",
                              "Validity", "Validity/IntervalsAndRollback", "Validity/ValidationAndPreconditions",
                              "Validity/PlainLinkRejectsValidity", "Validity/AuthorizationAndProperties",
                              "Validity/Cardinality", "Validity/HiddenConflict",
                              "Validity/ConcurrentCreate", "Validity/ConcurrentCorrections", "Validity/ExpansionRacesCreate",
                              *("Validity/Cardinality/"+name for name in ("N:M", "1:N", "N:1", "1:1")))]

MANAGED_TRANSACTIONS = ["Test"+driver+"Managed"+case
                        for driver in ("MySQL", "PostgreSQL")
                        for case in ("ObjectTransactions", "ObjectTransactions/CreateReferencesAndReceipts",
                                     "ObjectTransactions/UpdateDeleteAndETags", "ObjectTransactions/UniqueConflictRollback",
                                     "ObjectTransactions/ReferenceWritePermissions/forbidden_field",
                                     "ObjectTransactions/ReferenceWritePermissions/forbidden_row",
                                     "ObjectTransactions/ReceiptAuthorization", "MixedTransactions",
                                     *("MixedTransactions/"+name for name in (
                                         "EndpointReferencesAndRecovery", "ReplaceAndDeleteEndpoint",
                                         "RollbackAndFailureReceipts", "LinkPropertyPermissions")),
                                     "TemporalTransactions", "OrderedTransactions", "TransactionDeleteAccess",
                                     "TransactionContexts",
                                     *("TransactionContexts/"+name for name in (
                                         "ContextRefCommitAndReplay", "InvalidContextRefs", "SameContextCycleRollback",
                                         "ContextReadRollback", "ContextReadRevocation", "FailedReceiptAfterContextLoss")),
                                     "TransactionReceipts",
                                     *("TransactionReceipts/"+name for name in (
                                         "ConcurrentSameKey", "ConcurrentPreflightFailure", "ConcurrentDifferentIntents",
                                         "DeniedPreflightStaysFailed", "CommittedReceiptSurvivesRejection",
                                         "PrecommitRevocation", "GuardUnavailable", "ProgressError", "ProgressCanceled")))]
MANAGED_TRANSACTIONS += ["TestPostgreSQLManagedCompositionRejection"+case
                         for case in ("", "/cascadeWithoutComposition", "/cascadeWithOrdering")]

MANAGED_COMPOSITION = ["Test"+driver+"ManagedComposition"+case
                       for driver in ("MySQL", "PostgreSQL")
                       for case in ("", "/UniqueOwnership", "/BatchOwnership", "/ConcurrentCycle", "/TransferAndRollback",
                                    "/RequiredOwnerCreation", "/RequiredOwnerFinalState")]
MANAGED_COMPOSITION.append("TestPostgreSQLManagedCompositionPublication")

MANAGED_CASCADE = ["Test"+driver+"ManagedCascade"+case
                   for driver in ("MySQL", "PostgreSQL")
                   for case in ("", "HTTP", "/PreviewConfirmReplay", "/Authorization", "/ETagChanges",
                                "/SessionRollback", "/AdditionalReferences", "/BatchRecovery", "/CorruptReceipt")]
MANAGED_CASCADE += ["TestPostgreSQLManagedCascadeSavepoint", "TestMySQLCascadeBatchRecoveryAndRollback"]
MANAGED_CASCADE += ["TestPostgreSQLManagedCascadeReferences"+case
                    for case in ("", "/Valid", "/MissingTreeFK", "/MissingUnrelatedFK", "/WrongColumn",
                                 "/WrongTarget", "/ReversedColumns", "/SingleColumn", "/DeleteCascade", "/UpdateNoAction",
                                 "/NotValidated", "/Deferrable", "/RowSecurity", "/CrossSchema", "/UnknownTable",
                                 "/UnregisteredManagedName", "/IncomingEdgeFK", "/Restored", "/TenantIsolation",
                                 "/PendingComputation", "/ContextOnly", "/CorruptGateAndMissingFKs", "/ChangedGateDigest")]


RECOVERY = ["TestMySQLTransactionLinksAfterThrottling/" + case
            for case in ("queue_timeout", "queue_full", "revoked_before_retry")]

CROSS_CAPACITY_CASES = ("first_page", "continuation", "aggregate", "large_second_relation", "edge_budget", "aggregate_path_limit")
MYSQL_CROSS_CAPACITY = ["TestCrossSourceRowCapacity/"+case for case in CROSS_CAPACITY_CASES]
CROSS_LINKS_CAPACITY = MYSQL_CROSS_CAPACITY + ["TestPostgreSQLCrossSourceRowCapacity/"+case for case in CROSS_CAPACITY_CASES]
CAPACITY = ["TestMySQLQueryCapacityBaseline", "TestMySQLMixedWriteCapacityBaseline",
            "TestMySQLConcurrentCapacityBaseline"] + MYSQL_CROSS_CAPACITY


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
            command = 'PGPASSWORD="$POSTGRES_PASSWORD" exec psql -h127.0.0.1 -U postgres -XqAt -v ON_ERROR_STOP=1'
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


def migrate_data_platform(pg, database="registry"):
    settings = {"ONTOLOGY_DATA_DB_DRIVER": "postgresql", "ONTOLOGY_DATA_POSTGRES_DSN": pg.dsn(database)}
    result = subprocess.run(["go", "-C", "services/data", "run", "./cmd/server", "-migrate"],
                            cwd=ROOT, env=isolated_environment(settings), capture_output=True, timeout=180)
    if result.returncode:
        raise RuntimeError("PostgreSQL Data platform migration failed")
    if database == "readiness":
        return {"DATA_POSTGRES_READY_TEST_DSN": pg.dsn("readiness")}
    return {"DATA_POSTGRES_SOURCE_REGISTRY_TEST_DSN": pg.dsn("registry"),
            "DATA_POSTGRES_MIGRATION_TEST_DSN": pg.dsn("registry"),
            "DATA_POSTGRES_SAVED_TEST_DSN": pg.dsn("registry"),
            "DATA_POSTGRES_MANAGED_TEST_DSN": pg.dsn("registry"),
            "DATA_POSTGRES_READ_TEST_DSN": pg.dsn("registry"),
            "DATA_POSTGRES_WRITE_TEST_DSN": pg.dsn("registry"),
            "DATA_POSTGRES_RELATION_TEST_DSN": pg.dsn("registry")}


def source_tls_fixture(cleanup, mysql, pg):
    # Only the disposable MySQL image ships openssl. Send the ephemeral
    # private key to the disposable PostgreSQL container over stdin.
    pair = docker("exec", mysql.id, "openssl", "req", "-x509", "-newkey", "rsa:2048",
                  "-noenc", "-days", "1", "-subj", "/CN=cloud.example.org",
                  "-addext", "subjectAltName=DNS:cloud.example.org",
                  "-keyout", "/dev/stdout", "-out", "/dev/stdout")
    key, marker, cert = pair.partition("-----BEGIN CERTIFICATE-----")
    if not key.startswith("-----BEGIN PRIVATE KEY-----") or not marker or not cert.endswith("-----END CERTIFICATE-----"):
        raise RuntimeError("invalid temporary TLS certificate")
    pem = marker+cert+"\n"
    for filename, value in (("server.key", key), ("server.crt", pem)):
        docker("exec", "-i", "-u", "postgres", pg.id, "sh", "-ec",
               'umask 077; cat > "$PGDATA/'+filename+'"', sql=value)
    pg.sql("ALTER SYSTEM SET ssl = on; SELECT pg_reload_conf();")
    for _ in range(30):
        if pg.sql("SHOW ssl;") == "on":
            break
        time.sleep(.2)
    else:
        raise RuntimeError("temporary PostgreSQL TLS startup timed out")
    ca = Path(cleanup.enter_context(tempfile.TemporaryDirectory())) / "root.pem"
    ca.write_text(pem, encoding="ascii")
    return {"SOURCE_TLS_TEST_CA": str(ca), "SOURCE_TLS_TEST_PORT": pg.address.split(":")[1],
            "SOURCE_TLS_TEST_PASSWORD": pg.password}


def fixtures(cleanup, suite):
    require_local([MYSQL, POSTGRES])
    mysql = Database(cleanup, MYSQL)
    pg = Database(cleanup, POSTGRES)
    if suite == "data-cross-links-capacity":
        mysql.setup(["platform"])
        pg.setup(["registry", "source"])
        return {**migrate_data_platform(pg), "MYSQL_TEST_DSN": mysql.dsn("platform"),
                "POSTGRES_SOURCE_TEST_DSN": pg.dsn("source"), "ONTOLOGY_TEST_CAPACITY": "1"}

    if suite == "capacity":
        mysql.setup(["platform"])
        pg.setup(["source"])
        return {"MYSQL_TEST_DSN": mysql.dsn("platform"), "POSTGRES_SOURCE_TEST_DSN": pg.dsn("source"),
                "ONTOLOGY_TEST_CAPACITY": "1"}

    if suite in ("data-fulltext", "data-runtime", "data-inheritance", "data-saved", "data-reads", "data-writes", "data-relations", "data-edges", "data-transactions", "data-composition", "data-cascade", "data-snapshot-worker", "data-csv", "data-collaboration", "data-lifecycle-compute", "data-lifecycle", "data-routing", "data-approvals", "data-files"):
        mysql.setup(["platform"])
        pg.setup(["registry"])
        return {**migrate_data_platform(pg), "MYSQL_TEST_DSN": mysql.dsn("platform")}

    if suite == "data-capabilities":
        mysql.setup(["platform"])
        pg.setup(["registry", "readiness"])
        return {**migrate_data_platform(pg), **migrate_data_platform(pg, "readiness"),
                "MYSQL_TEST_DSN": mysql.dsn("platform")}

    if suite == "data-mapped-command":
        mysql.setup(["dedicated", "shared"])
        pg.setup(["registry", "dedicated", "shared"])
        return {**migrate_data_platform(pg),
                "MAPPED_WRITE_TEST_DSN": mysql.dsn("dedicated"),
                "MAPPED_SHARED_WRITE_TEST_DSN": mysql.dsn("shared"),
                "MAPPED_POSTGRES_WRITE_TEST_DSN": pg.dsn("dedicated"),
                "MAPPED_POSTGRES_SHARED_WRITE_TEST_DSN": pg.dsn("shared")}

    if suite in ("data-registry", "data-semantic", "data-mapped-links", "data-cross-links"):
        mysql.setup(["platform", "source"])
        pg.setup(["registry", "source", "other"] if suite == "data-cross-links" else ["registry", "source"])
        settings = {**migrate_data_platform(pg), "MYSQL_TEST_DSN": mysql.dsn("platform"),
                    "MYSQL_SOURCE_TEST_DSN": mysql.dsn("source"), "POSTGRES_SOURCE_TEST_DSN": pg.dsn("source")}
        if suite == "data-cross-links":
            settings["POSTGRES_SECOND_SOURCE_TEST_DSN"] = pg.dsn("other")
        return settings

    wrong = Database(cleanup, MYSQL, "--ngram-token-size=3")
    mysql.setup(["platform", "source", "dedicated", "shared", "referencing"])
    pg.setup(["source", "other", "dedicated", "shared", "fulltext", "registry"])
    ready = {}
    if suite == "regression":
        # The readiness test changes catalog fixtures, never the shared platform.
        pg.sql("CREATE DATABASE security_readiness;")
        ready = migrate_data_platform(pg, "readiness")
    if suite in ("sources", "regression"):
        ready.update(source_tls_fixture(cleanup, mysql, pg))
    wrong.setup(["ngram"])
    limited = secrets.token_hex(24)
    mysql.sql(f"CREATE USER 'limited'@'%' IDENTIFIED BY '{limited}';\n"
              "GRANT SELECT, INSERT, UPDATE, DELETE ON security_dedicated.* TO 'limited'@'%';")
    return {
        **migrate_data_platform(pg), **ready,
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
           if not k.upper().endswith("DSN") and not k.upper().startswith(("ONTOLOGY_", "PG", "MYSQL_", "GOFLAGS", "IDENTITY_TEST_", "DATA_TEST_", "SOURCE_TLS_TEST_"))}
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
        status = routing_status(test, line)
        if status:
            print(test, status)
        if metric and capacity and metric[1].startswith("fixed path exceeded request budget"):
            failures.add(test+"/fixed_path")
        if (metric and test == "TestPostgreSQLSchemaFamilyAdditionAndRecovery" and
                re.fullmatch(r"prepares=4 admitted=[1-4] limited=[0-3] applied=1", metric[1])):
            print(test, metric[1])
        elif (metric and test in ("TestMySQLCascadeBatchRecoveryAndRollback", "TestMySQLManagedCascade/BatchRecovery",
                                  "TestPostgreSQLManagedCascade/BatchRecovery") and
              re.fullmatch(r"batch_create objects=49 links=49 elapsed_ms=\d+\.\d{3}", metric[1])):
            print(test, metric[1])
        elif metric and test.endswith("/SplitExecutionProcesses/MultiWorkerQueue") and re.fullmatch(
                r"jobs=32 limited=1 worker_claims=\[\d+ \d+\] queue_P95_ms=\d+ queue_P99_ms=\d+ "
                r"drain_s=\d+\.\d{2} jobs_per_s=\d+\.\d{2}", metric[1]):
            print(test, metric[1])
        elif metric and capacity and re.fullmatch(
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
TestPostgreSQLDynamicResultTypes
TestPostgreSQLPool
TestPostgreSQLTransactions
TestPostgreSQLMigrations
TestPostgreSQLPermissions
TestPostgreSQLMigrations/concurrent_setup
TestPostgreSQLMigrations/changed_and_unconfirmed
TestPostgreSQLMigrations/rollback_and_retry
TestPostgreSQLMigrations/cancel_blocked_ddl_and_resume
TestPostgreSQLMigrations/lock_timeout_and_release
TestPostgreSQLMigrations/setup_rollback_and_replay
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


SQLITE_REGRESSION = ["TestSQLite"+case+suffix
                     for case in ("MappedPublicationQuery", "MappedWrites", "LinkNavigation", "LinkWrites")
                     for suffix in ("", "/mysql", "/postgresql")]
SQLITE_REGRESSION += ["TestSQLiteExactAggregate", "TestSQLiteLookupIndex", "TestSQLiteSharedSumAvg",
                      "TestSQLiteSharedSumAvgEmptyAndStandalone", "TestSQLiteSharedSumAvgRows"]


def selection(suite):
    # The regression run excludes only the separately measured suites.
    required = {"capacity": CAPACITY, "models": MODELS, "recovery": RECOVERY, "data-registry": SOURCE_REGISTRY,
                "data-mapped-links": MAPPED_LINKS, "data-cross-links": CROSS_LINKS,
                "data-mapped-fulltext": MAPPED_FULLTEXT, "data-cross-links-capacity": CROSS_LINKS_CAPACITY,
                "data-saved": SAVED_STORES, "data-managed": MANAGED_TABLES, "data-reads": MANAGED_READS,
                "data-writes": MANAGED_WRITES, "data-relations": MANAGED_RELATIONS, "data-edges": MANAGED_EDGES,
                "data-transactions": MANAGED_TRANSACTIONS, "data-composition": MANAGED_COMPOSITION,
                "data-cascade": MANAGED_CASCADE, "data-addition": MANAGED_ADDITIONS,
                "data-alteration": MANAGED_ALTERATIONS, "data-retirement": MANAGED_RETIREMENT,
                "data-files": PROPERTY_FILES, "data-mapped-csv": MAPPED_CSV + MAPPED_CSV_CONTROL,
                "data-semantic": SEMANTIC, "data-fulltext": FULLTEXT, "data-runtime": RUNTIME_READS, "data-inheritance": INHERITANCE,
                "data-quality": PLATFORM_QUALITY + QUALITY_CONTROL,
                "data-capabilities": PLATFORM_CAPABILITIES, "data-definition-lifecycle": DEFINITION_LIFECYCLE,
                "data-projection": MAPPED_PROJECTION,
                "data-mapped-command": MAPPED_COMMAND,
                "data-mapped": MAPPED_PLATFORM + ["TestPostgresMappedWritesAndPublication"],
                "data-snapshot-worker": SNAPSHOT_WORKERS, "data-csv": CSV_WORKERS,
                "data-collaboration": RECORD_COLLABORATION, "data-lifecycle-compute": LIFECYCLE_COMPUTE,
                "data-lifecycle": RECORD_LIFECYCLE, "data-routing": LIFECYCLE_ROUTING + ROUTING_ADMISSION,
                "data-approvals": STAGE_APPROVALS + APPROVAL_ROUTES + ROUTING_ADMISSION,
                "regression": SOURCES + SQLITE_REGRESSION + ["TestCloudDirectEndpoint", "TestWriteStatementsAttemptScope"] + RECOVERY + DATA_MIGRATION_ROOTS + DATA_MIGRATION_CASES +
                              SAVED_STORES + MANAGED_TABLES + MANAGED_READS + MANAGED_WRITES + MANAGED_RELATIONS + MANAGED_EDGES +
                              MANAGED_TRANSACTIONS + MANAGED_COMPOSITION + MANAGED_CASCADE + MANAGED_ADDITIONS +
                              MANAGED_ALTERATIONS + MANAGED_RETIREMENT + SNAPSHOT_WORKERS + CSV_WORKERS + RECORD_COLLABORATION +
                              LIFECYCLE_COMPUTE + RECORD_LIFECYCLE + LIFECYCLE_ROUTING + STAGE_APPROVALS + PROPERTY_FILES + MAPPED_PLATFORM + MAPPED_COMMAND + MAPPED_CSV + DEFINITION_LIFECYCLE + PLATFORM_CAPABILITIES + PLATFORM_QUALITY + INHERITANCE + RUNTIME_READS + FULLTEXT + SEMANTIC +
                              [case for case in MAPPED_PROJECTION if case not in SOURCES]}.get(suite, SOURCES)
    excluded = suite == "regression"
    cases = CAPACITY + CROSS_LINKS_CAPACITY + MODELS if excluded else required
    roots = sorted({name.split("/")[0] for name in cases})
    return required, "-skip" if excluded else "-run", "^(" + "|".join(roots) + ")$"


METADATA_CASES = """
ActionTargetsLifecycleAndIsolation
BusinessDirectoryUsesCurrentBusinessIdentity
CalculationPathEndpointsAndIntermediateEnums
CalculationPathEndpointsAndIntermediateEnums/context-link
CalculationPathEndpointsAndIntermediateEnums/cross-tenant-link
CalculationPathEndpointsAndIntermediateEnums/final-field
CalculationPathEndpointsAndIntermediateEnums/intermediate-enum
CalculationPathEndpointsAndIntermediateEnums/intermediate-field
CalculationPathEndpointsAndIntermediateEnums/mapped-link
CalculationPathEndpointsAndIntermediateEnums/wrong-direction
CalculationPathEndpointsAndIntermediateEnums/wrong-neighbor
ConditionalCalculationResolvesNeighborEnums
DataQualityResolvesCurrentEnumRules
DefinitionDependencyImpact
DefinitionDependencyImpact/bytes
DefinitionDependencyImpact/definitions
DefinitionDependencyImpact/edges
DefinitionDependencyImpact/output
DefinitionDependencyImpact/single-json
DraftDirectoryViewsAndEditAuthorization
EnumDefaultsDependentsAndDetachedMetadata
LifecycleAndPublicationRecovery
LinkMappingLifecycleAndIsolation
LinkMappingLifecycleAndIsolation/delete_only_empty_directories
LinkMappingLifecycleAndIsolation/draft_move_protects_destination_group
PythonPublicationAndActionBinding
PythonPublicationAndActionBinding/action_admission_waits_for_lifecycle_row
PythonPublicationAndActionBinding/enum_admission_rejects_locked_rows
PythonPublicationAndActionBinding/function_admission_waits_for_lifecycle_row
SchemaFamilyPublication
SchemaFamilyPublication/abstract_conversion_preserves_descendant_choices_and_requires_separate_family_publication
SchemaFamilyPublication/activation_acknowledgement_loss
SchemaFamilyPublication/alteration_rechecks_all-member_hidden_references_and_policies
SchemaFamilyPublication/audit_failure_rolls_back_every_member
SchemaFamilyPublication/concurrent_retries_keep_one_intent_and_audit
SchemaFamilyPublication/copy_instructions_are_per_member_and_require_every_source_read_permission
SchemaFamilyPublication/hidden_draft_disabled_and_stale_context
SchemaFamilyPublication/incomplete_receipt_keeps_original_manifest
SchemaFamilyPublication/known_rejection_releases_intent
SchemaFamilyPublication/metadata_names_operands_and_original-operation_recovery
SchemaFamilyPublication/middle-root_includes_external_ancestor_context
SchemaFamilyPublication/preview_and_whole-family_commit
SchemaFamilyPublication/real_identity_authorization_does_not_self-deadlock_on_policy_impact
SchemaFamilyPublication/retirement_then_removal_reserves_inherited_identity_permanently
SchemaFamilyPublication/revocation_before_commit_requires_authorized_recovery
SchemaInheritancePublicationAndFamily
SchemaReparentAuthorityAndOriginalRecovery
""".split()


def compare_data_catalogs(mysql, pg):
    # Compare public application structures only. Never print row values,
    # credentials or the text of a database error on a failed fixture.
    def compare(label, mysql_query, pg_query):
        left = sorted(mysql.sql("USE security_data;\n"+mysql_query+";").splitlines())
        right = sorted(pg.sql("\\connect security_data\n"+pg_query+";").splitlines())
        if not left or left != right:
            for line in sorted(set(left) ^ set(right))[:6]:
                if re.fullmatch(r"af_data_[a-zA-Z0-9_:.,=]+", line):
                    print("MySQL" if line in left else "PostgreSQL", label, line)
            raise RuntimeError(f"Data catalog {label} differ ({len(left)} vs {len(right)})")
        print(f"catalog_{label}={len(left)}", flush=True)
        return len(left)

    tables = compare("tables",
                     "SELECT table_name FROM information_schema.tables WHERE table_schema=DATABASE() AND LEFT(table_name,8)='af_data_'",
                     "SELECT tablename FROM pg_tables WHERE schemaname='public' AND LEFT(tablename,8)='af_data_'")
    if tables != 34:
        raise RuntimeError("unexpected number of Data control tables")
    columns = "SELECT concat(table_name,'.',column_name,':',is_nullable) FROM information_schema.columns "
    compare("columns", columns+"WHERE table_schema=DATABASE() AND LEFT(table_name,8)='af_data_'",
            columns+"WHERE table_schema='public' AND LEFT(table_name,8)='af_data_'")
    defaults = ("SELECT concat(table_name,'.',column_name) FROM information_schema.columns "
                "WHERE LEFT(table_name,8)='af_data_' AND column_default IS NOT NULL AND table_schema=")
    compare("defaults", defaults+"DATABASE()", defaults+"'public'")
    compare("indexes", """SELECT concat(table_name,':',IF(index_name='PRIMARY','p',IF(non_unique,'i','u')),':',
            GROUP_CONCAT(concat(column_name,':',collation) ORDER BY seq_in_index SEPARATOR ','))
            FROM information_schema.statistics WHERE table_schema=DATABASE() AND LEFT(table_name,8)='af_data_'
            GROUP BY table_name,index_name,non_unique""",
            """SELECT concat(tab.relname,':',CASE WHEN i.indisprimary THEN 'p' WHEN i.indisunique THEN 'u' ELSE 'i' END,':',
            string_agg(concat(a.attname,':',CASE WHEN (i.indoption[k.n-1] & 1) = 1 THEN 'D' ELSE 'A' END),',' ORDER BY k.n))
            FROM pg_index i JOIN pg_class tab ON tab.oid=i.indrelid
            JOIN LATERAL unnest(i.indkey) WITH ORDINALITY k(attnum,n) ON true
            JOIN pg_attribute a ON a.attrelid=tab.oid AND a.attnum=k.attnum
            WHERE tab.relnamespace='public'::regnamespace AND LEFT(tab.relname,8)='af_data_'
            GROUP BY tab.relname,i.indexrelid,i.indisprimary,i.indisunique""")
    fks = compare("foreign_keys", """SELECT concat(k.table_name,':',k.referenced_table_name,':',
            IF(r.delete_rule='CASCADE','cascade','restrict'),':',
            GROUP_CONCAT(concat(k.column_name,'=',k.referenced_column_name) ORDER BY k.ordinal_position SEPARATOR ','))
            FROM information_schema.key_column_usage k JOIN information_schema.referential_constraints r
            USING (constraint_schema,constraint_name,table_name)
            WHERE k.table_schema=DATABASE() AND LEFT(k.table_name,8)='af_data_'
            GROUP BY k.table_name,k.referenced_table_name,k.constraint_name,r.delete_rule""",
            """SELECT concat(t.relname,':',p.relname,':',CASE c.confdeltype WHEN 'c' THEN 'cascade'
            WHEN 'r' THEN 'restrict' WHEN 'a' THEN 'restrict' ELSE 'other' END,':',
            string_agg(concat(a.attname,'=',b.attname),',' ORDER BY k.n))
            FROM pg_constraint c JOIN pg_class t ON c.conrelid=t.oid JOIN pg_class p ON c.confrelid=p.oid
            JOIN LATERAL unnest(c.conkey,c.confkey) WITH ORDINALITY k(child,parent,n) ON true
            JOIN pg_attribute a ON a.attrelid=t.oid AND a.attnum=k.child
            JOIN pg_attribute b ON b.attrelid=p.oid AND b.attnum=k.parent
            WHERE t.relnamespace='public'::regnamespace AND LEFT(t.relname,8)='af_data_' AND c.contype='f'
            GROUP BY t.relname,p.relname,c.oid,c.confdeltype""")
    if fks != 7:
        raise RuntimeError("unexpected Data foreign key count")


DATA_MIGRATION_ROOTS = ["TestDataPostgreSQLMigrationList", "TestPostgreSQLDataJournal", "TestPostgreSQLDataCore",
                        "TestPostgreSQLDataWorkflow", "TestPostgreSQLDataRecords"]
DATA_MIGRATION_CASES = """
TestPostgreSQLDataCore/gate_composition_and_global_operation
TestPostgreSQLDataCore/outbox_and_migration_defaults
TestPostgreSQLDataCore/property_file_list_and_binary_boundaries
TestPostgreSQLDataCore/receipt_scopes_and_byte_limits
TestPostgreSQLDataCore/source_keys_and_mapping_ownership
TestPostgreSQLDataRecords/CSV_controls_and_chunks
TestPostgreSQLDataRecords/composition_ownership
TestPostgreSQLDataRecords/family_operation_ownership
TestPostgreSQLDataRecords/saved_queries_and_shared_snapshots
TestPostgreSQLDataRecords/semantic_vector_identity
TestPostgreSQLDataRecords/unsigned_history_ordinal
""".split()


def build_data_binary(cleanup):
    temp = Path(cleanup.enter_context(tempfile.TemporaryDirectory()))
    binary = str(temp / ("data.exe" if os.name == "nt" else "data"))
    subprocess.run(["go", "-C", "services/data", "build", "-o", binary, "./cmd/server"],
                   cwd=ROOT, env=isolated_environment({}), timeout=240, check=True)
    return binary


def data_migration_suite():
    require_local([MYSQL, POSTGRES])
    with ExitStack() as cleanup:
        binary = build_data_binary(cleanup)
        pg = Database(cleanup, POSTGRES)
        mysql = Database(cleanup, MYSQL)
        pg.setup(["data", "rollback"])
        mysql.setup(["data"])
        boot = isolated_environment({"ONTOLOGY_DATA_DB_DRIVER": "postgresql",
                                     "ONTOLOGY_DATA_POSTGRES_DSN": pg.dsn("data"),
                                     "ONTOLOGY_MYSQL_DSN": mysql.dsn("data")})

        def invoke(env, flags, expected=None):
            start = time.monotonic()
            result = subprocess.run([binary, *flags], env=env, capture_output=True, timeout=60)
            elapsed = time.monotonic()-start
            if expected is None and result.returncode:
                raise RuntimeError("explicit Data migration failed")
            if expected and (not result.returncode or expected.encode() not in result.stderr):
                raise RuntimeError("Data migration guard was not enforced")
            return elapsed

        def count(name, query="SELECT count(*) FROM pg_tables WHERE schemaname='public'"):
            return pg.sql("\\connect security_"+name+"\n"+query+";").splitlines()[-1]

        invoke(boot, [], "请检查显式迁移")
        init_flags = ["-initialize-mapped-writes", "-tenant", "isolated", "-schema", "test"]
        invoke(boot, init_flags, "请检查显式迁移")
        invoke(boot, ["-migrate", *init_flags], "须分别显式执行")
        invoke(boot, ["-initialize-mapped-writes"], "须同时指定")
        for flags in ([], ["-migrate"], init_flags):
            invoke({**boot, "ONTOLOGY_DATA_POSTGRES_DSN": ""}, flags, "须配置")
        invoke({**boot, "ONTOLOGY_DATA_DB_DRIVER": "unknown"}, [], "不支持的 Data 存储驱动")
        if count("data") != "0":
            raise RuntimeError("Data startup modified the empty database")
        # An existing table in the last group must roll back the entire batch.
        pg.sql("\\connect security_rollback\nCREATE TABLE af_data_composition_owners (fixture integer);")
        rollback = {**boot, "ONTOLOGY_DATA_POSTGRES_DSN": pg.dsn("rollback")}
        failed = invoke(rollback, ["-migrate"], "显式迁移失败")
        if count("rollback") != "1":
            raise RuntimeError("Data migration left partial state")
        pg.sql("\\connect security_rollback\nDROP TABLE af_data_composition_owners;")
        replay = invoke(rollback, ["-migrate"])
        if count("rollback") != "35":
            raise RuntimeError("incomplete Data migration after rollback")
        print(f"rollback_s={failed:.3f} replay_s={replay:.3f}", flush=True)
        for driver, env in (("postgresql", boot), ("mysql", isolated_environment({
                "ONTOLOGY_MYSQL_DSN": mysql.dsn("data")}))):
            for attempt in range(2):
                elapsed = invoke(env, ["-migrate"])
                query = "SELECT count(*) FROM af_storage_migrations WHERE service='data' AND status='succeeded'"
                total = count("data", query) if driver == "postgresql" else mysql.sql("USE security_data;\n"+query+";")
                if total != ("57" if driver == "postgresql" else "50"):
                    raise RuntimeError("unexpected Data migration count: "+total)
                print(f"{driver} run={attempt+1} migrations={total} elapsed_s={elapsed:.3f}", flush=True)
            if driver == "postgresql" and mysql.sql(
                    "SELECT count(*) FROM information_schema.tables WHERE table_schema='security_data';") != "0":
                raise RuntimeError("PostgreSQL Data migration touched MySQL")
        compare_data_catalogs(mysql, pg)
        # A recorded migration must not mask changed or missing function code.
        pg.sql("\\connect security_rollback\nALTER FUNCTION public.af_data_bigrams(text) RESET ALL;")
        invoke(rollback, ["-migrate"], "显式迁移失败")
        invoke(rollback, [], "请检查显式迁移")
        pg.sql("\\connect security_rollback\nDROP FUNCTION public.af_data_bigrams(text);")
        invoke(rollback, ["-migrate"], "显式迁移失败")
        if count("rollback", "SELECT count(*) FROM pg_proc WHERE proname='af_data_bigrams'") != "0":
            raise RuntimeError("Data replay unexpectedly replaced a missing function")
        pg.sql("\\connect security_rollback\nUPDATE af_storage_migrations SET checksum=repeat('x',64) "
               "WHERE service='data' AND migration_id='data_001_gates';")
        invoke(rollback, ["-migrate"], "迁移记录异常")
        invoke(rollback, [], "请检查显式迁移")
        invoke(rollback, init_flags, "请检查显式迁移")
        if count("rollback", "SELECT count(*) FROM af_storage_migrations WHERE service='data' "
                 "AND migration_id='data_001_gates' AND checksum=repeat('x',64)") != "1":
            raise RuntimeError("Data migration replaced a mismatched checksum")
        required = DATA_MIGRATION_ROOTS
        env = isolated_environment({"DATA_POSTGRES_MIGRATION_TEST_DSN": pg.dsn("data")})
        result = subprocess.run(["go", "-C", "services/data", "test", "-json", "-count=1", "-timeout=2m",
                                 "-run", "^("+"|".join(required)+")$", "."], cwd=ROOT, env=env,
                                capture_output=True, encoding="utf-8", timeout=180)
        verify((json.loads(line) for line in result.stdout.splitlines()), required+DATA_MIGRATION_CASES, False)
        if result.returncode:
            raise RuntimeError("Data PostgreSQL migration suite failed")


def data_process_suite():
    require_local([MYSQL, POSTGRES, OPA])
    with ExitStack() as cleanup:
        temp = Path(cleanup.enter_context(tempfile.TemporaryDirectory()))
        mysql = Database(cleanup, MYSQL)
        pg = Database(cleanup, POSTGRES)
        for db in (mysql, pg):
            db.setup(["process", "data_process"])
        settings = {"ONTOLOGY_TEST_OPA_URL": start_opa(cleanup)}
        for service, database in (("metadata", "process"), ("data", "data_process")):
            prefix = "ONTOLOGY_"+service.upper()
            key = "ONTOLOGY_TEST_"+service.upper()
            binary = str(temp / (service+".exe" if os.name == "nt" else service))
            subprocess.run(["go", "-C", "services/"+service, "build", "-o", binary, "./cmd/server"],
                           cwd=ROOT, env=isolated_environment({}), timeout=240, check=True)
            settings[key+"_BINARY"] = binary
            settings[key+"_DSN"] = mysql.dsn(database)
            settings[key+"_POSTGRES_DSN"] = pg.dsn(database)
            for driver, dsn_key, source in (("mysql", "ONTOLOGY_MYSQL_DSN", mysql),
                                            ("postgresql", prefix+"_POSTGRES_DSN", pg)):
                env = isolated_environment({prefix+"_DB_DRIVER": driver, dsn_key: source.dsn(database)})
                result = subprocess.run([binary, "-migrate"], env=env, capture_output=True, timeout=90)
                if result.returncode:
                    raise RuntimeError(service+" process fixture migration failed for "+driver)
        test = "TestDataServerProcess"
        result = subprocess.run(["go", "-C", "tests/integration", "test", "-json", "-count=1",
                                 "-timeout=4m", "-run", "^"+test+"$", "."], cwd=ROOT,
                                env=isolated_environment(settings), capture_output=True, encoding="utf-8", timeout=300)
        events = [json.loads(line) for line in result.stdout.splitlines()]
        verify(events, [test, test+"/MySQL", test+"/PostgreSQL"], False)
        if result.returncode:
            raise RuntimeError("Data process tests failed")
        for name, (p50, p95, p99) in process_latency_metrics(events).items():
            print(f"{name.split('/', 1)[1]} samples=100 rows=1 p50_ns={p50} p95_ns={p95} p99_ns={p99}")


def metadata_suite():
    require_local([MYSQL, POSTGRES, OPA])
    with ExitStack() as cleanup:
        temp = Path(cleanup.enter_context(tempfile.TemporaryDirectory()))
        binary = str(temp / ("metadata.exe" if os.name == "nt" else "metadata"))
        subprocess.run(["go", "-C", "services/metadata", "build", "-o", binary, "./cmd/server"],
                       cwd=ROOT, env=isolated_environment({}), timeout=240, check=True)
        pg = Database(cleanup, POSTGRES)
        mysql = Database(cleanup, MYSQL)
        pg.setup(["metadata", "module", "process", "http"])
        mysql.setup(["metadata", "process", "http", "http_data", "http_data_pg"])
        boot = isolated_environment({"ONTOLOGY_METADATA_DB_DRIVER": "postgresql",
                                     "ONTOLOGY_METADATA_POSTGRES_DSN": pg.dsn("metadata"),
                                     "ONTOLOGY_MYSQL_DSN": mysql.dsn("metadata")})

        def pg_count(query):
            return pg.sql("\\connect security_metadata\n"+query).splitlines()[-1]

        no_pg = dict(boot)
        del no_pg["ONTOLOGY_METADATA_POSTGRES_DSN"]
        missing = subprocess.run([binary, "-migrate"], env=no_pg, capture_output=True, timeout=20)
        if not missing.returncode or "未配置 Metadata PostgreSQL".encode() not in missing.stderr:
            raise RuntimeError("missing PostgreSQL DSN was not rejected")
        for flags in ([], ["-bootstrap-admin"], ["-migrate", "-bootstrap-admin"]):
            result = subprocess.run([binary, *flags], env=boot, capture_output=True, timeout=20)
            expected = "不能同时指定" if len(flags) == 2 else "请检查显式迁移"
            if not result.returncode or expected.encode() not in result.stderr:
                raise RuntimeError("unexpected Metadata PostgreSQL runtime access")
        if pg_count("SELECT count(*) FROM pg_tables WHERE schemaname='public';") != "0":
            raise RuntimeError("Metadata startup modified the empty database")
        for driver, env in (("postgresql", boot), ("mysql", isolated_environment({
                "ONTOLOGY_MYSQL_DSN": mysql.dsn("metadata")}))):
            for attempt in range(2):
                start = time.monotonic()
                result = subprocess.run([binary, "-migrate"], env=env, capture_output=True, timeout=40)
                elapsed = time.monotonic()-start
                if result.returncode:
                    raise RuntimeError("Metadata migration failed for "+driver)
                query = "SELECT count(*) FROM af_storage_migrations WHERE service='metadata' AND status='succeeded';"
                count = pg_count(query) if driver == "postgresql" else mysql.sql("USE security_metadata;\n"+query)
                if count != ("38" if driver == "postgresql" else "24"):
                    raise RuntimeError("unexpected number of Metadata migrations for "+driver+": "+count)
                print(f"{driver} run={attempt+1} migrations={count} elapsed_s={elapsed:.3f}", flush=True)
            if driver == "postgresql" and mysql.sql(
                    "SELECT count(*) FROM information_schema.tables WHERE table_schema='security_metadata';") != "0":
                raise RuntimeError("Metadata migration fell back to MySQL")
        constraints = "TestPostgreSQLMetadataConstraints"
        initialization = "TestPostgreSQLMetadataInitialization"
        required = [constraints, initialization,
                    *[constraints+"/"+s for s in ("organization_names", "definition_names", "publication_intent_reuse",
                                                 "usernames", "role_names", "login_budget_buckets_and_binary_widths")],
                    initialization+"/af_identity_login_budget_key", initialization+"/af_identity_oauth_registration_guard"]
        required.extend(initialization+"/"+s for s in ("missing_metadata_entry", "unrecognized_identity_entry",
                                                      "metadata_status", "identity_checksum"))
        required.append("TestMySQLDefaultStorageRelocationAtomicityAndEvidence")
        required.extend("Test"+driver+name for driver in ("MySQL", "PostgreSQL") for name in METADATA_CASES)
        env = isolated_environment({"METADATA_POSTGRES_TEST_DSN": pg.dsn("module"),
                                    "METADATA_TEST_DSN": mysql.dsn("metadata"),
                                    "METADATA_POSTGRES_RUNTIME_TEST_DSN": pg.dsn("metadata")})
        result = subprocess.run(["go", "-C", "services/metadata", "test", "-json", "-count=1", "-timeout=3m", "."],
                                cwd=ROOT, env=env, capture_output=True, encoding="utf-8", timeout=240)
        verify((json.loads(line) for line in result.stdout.splitlines()), required, False)
        if result.returncode:
            raise RuntimeError("Metadata tests failed")

        opa = start_opa(cleanup)
        for db in (pg, mysql):
            for name in ("process", "http"):
                settings = {"ONTOLOGY_MYSQL_DSN": db.dsn(name)} if db.mysql else {
                    "ONTOLOGY_METADATA_DB_DRIVER": "postgresql", "ONTOLOGY_METADATA_POSTGRES_DSN": db.dsn(name)}
                result = subprocess.run([binary, "-migrate"], env=isolated_environment(settings),
                                        capture_output=True, timeout=40)
                if result.returncode:
                    raise RuntimeError("Metadata service fixture migration failed")

        def integration(test, settings, children=()):
            print("running", test, flush=True)
            result = subprocess.run(["go", "-C", "tests/integration", "test", "-json", "-count=1",
                                     "-timeout=2m", "-run", "^"+test+"$", "."], cwd=ROOT,
                                    env=isolated_environment({"ONTOLOGY_TEST_OPA_URL": opa, **settings}),
                                    capture_output=True, encoding="utf-8", timeout=180)
            verify((json.loads(line) for line in result.stdout.splitlines()),
                   [test, *[test+"/"+child for child in children]], False)
            if result.returncode:
                raise RuntimeError(test+" failed")

        integration("TestMetadataServerProcess", {
            "ONTOLOGY_TEST_METADATA_BINARY": binary,
            "ONTOLOGY_TEST_METADATA_DSN": mysql.dsn("process"),
            "ONTOLOGY_TEST_METADATA_POSTGRES_DSN": pg.dsn("process"),
        }, ("MySQL", "PostgreSQL"))
        integration("TestPostgreSQLMetadataAndOPAEndToEnd", {
            "ONTOLOGY_TEST_METADATA_POSTGRES_DSN": pg.dsn("http"),
            "ONTOLOGY_TEST_DATA_DSN": mysql.dsn("http_data_pg"),
        })
        integration("TestMySQLAndOPAEndToEnd", {
            "ONTOLOGY_TEST_METADATA_DSN": mysql.dsn("http"),
            "ONTOLOGY_TEST_DATA_DSN": mysql.dsn("http_data"),
        })


def start_opa(cleanup):
    cid = docker("run", "-d", "--pull=never", "--memory=128m", "-p", "127.0.0.1::8181",
                 "--mount", f"type=bind,source={ROOT/'deploy'/'opa'},target=/policy,readonly",
                 OPA, "run", "--server", "--addr=0.0.0.0:8181",
                 "/policy/ontology.rego", "/policy/data.example.json")
    if not re.fullmatch("[0-9a-f]{64}", cid):
        raise RuntimeError("missing owned OPA container ID")
    cleanup.callback(docker, "rm", "-f", "-v", cid)
    address = docker("port", cid, "8181/tcp")
    if not re.fullmatch(r"127\.0\.0\.1:\d+", address):
        raise RuntimeError("unexpected OPA binding")
    return "http://"+address


IDENTITY_CASES = """
ApprovalCandidateSelectors
BrowserSessions
CallablePoliciesBindTypeTenantAndRecheckRevocation
DiscardPolicyDraft
ExternalConnectionsAndOAuth
IdentityLifecycle
IdentityLifecycle/concurrent_administrator_removal_retains_one_effective_administrator
LinkPoliciesBindCurrentTenantAndStaySeparateFromEndpoints
MentionAccountDirectory
MentionTargetValidation
PermissionContextRechecksCollectedValuesAndSourceBindings
PermissionContextRechecksCollectedValuesAndSourceBindings/different_fields_cannot_combine_old_and_new_row_evidence
PermissionContextRechecksCollectedValuesAndSourceBindings/digest_only
PermissionContextRechecksCollectedValuesAndSourceBindings/equivalent_scalar_references_share_both_reads_without_changing_saved_policy
PermissionContextRechecksCollectedValuesAndSourceBindings/last_collected_operand_is_also_rechecked
PermissionContextRechecksCollectedValuesAndSourceBindings/lookup_fails
PermissionContextRechecksCollectedValuesAndSourceBindings/source_type
PermissionContextRechecksCollectedValuesAndSourceBindings/unique_selector
PermissionContextRechecksCollectedValuesAndSourceBindings/value_only
PermissionContextValidationResolutionAndRedaction
PolicyRejectsInFlightFamilyAlteration
PolicySaveRejectsInFlightFieldRetirement
RegistrationSharedCapacityAndExpiry
SharedLoginBudget
SharedMentionAccounts
UserGroupBudgets
UserGroupConcurrentUpdates
UserGroupDirectoryBudgets
UserGroupDirectoryBudgets/groups
UserGroupDirectoryBudgets/memberships
UserGroupLifecycle
""".split()


def run_model_evolution_http(settings, checks, nested=()):
    root = "TestModelEvolutionSessionsAndOPAEndToEnd"
    required = [root]+[root+"/"+name for name in (*checks, *nested)]
    result = subprocess.run(["go", "-C", "tests/integration", "test", "-json", "-count=1",
                             "-timeout=3m", "-run", "^"+root+"$/^("+"|".join(checks)+")$", "."],
                            cwd=ROOT, env=isolated_environment(settings), capture_output=True,
                            encoding="utf-8", timeout=240)
    verify((json.loads(line) for line in result.stdout.splitlines()), required, False)
    if result.returncode:
        raise RuntimeError("model evolution HTTP tests failed")


def managed_workflow_http_suite(checks):
    require_local([MYSQL, OPA])
    with ExitStack() as cleanup:
        mysql = Database(cleanup, MYSQL)
        mysql.setup(["metadata", "platform"])
        run_model_evolution_http({
            "ONTOLOGY_TEST_METADATA_DSN": mysql.dsn("metadata"),
            "ONTOLOGY_TEST_DATA_DSN": mysql.dsn("platform"),
            "ONTOLOGY_TEST_OPA_URL": start_opa(cleanup),
        }, checks)


def queue_http_suite():
    checks = ["HelpExamples", "CSVImport", "SavedQuerySnapshot", "CSVFieldReplacement",
              "MappedCSVImport", "SharedCSVImport", "MultiSourceCSVImport"]
    require_local([MYSQL, POSTGRES, OPA])
    with ExitStack() as cleanup:
        mysql = Database(cleanup, MYSQL)
        pg = Database(cleanup, POSTGRES)
        mysql.setup(["metadata", "platform", "csv_dedicated"])
        pg.setup(["csv_shared"])
        run_model_evolution_http({
            "ONTOLOGY_TEST_METADATA_DSN": mysql.dsn("metadata"),
            "ONTOLOGY_TEST_DATA_DSN": mysql.dsn("platform"),
            "ONTOLOGY_TEST_CSV_SOURCE_DSN": mysql.dsn("csv_dedicated"),
            "ONTOLOGY_TEST_SHARED_CSV_SOURCE_DSN": pg.dsn("csv_shared"),
            "ONTOLOGY_TEST_OPA_URL": start_opa(cleanup),
        }, checks, ["HelpExamples/OntologySQLFromGuide", "HelpExamples/CSVFromGuide"])


def identity_suite():
    require_local([MYSQL, POSTGRES, OPA])
    with ExitStack() as cleanup:
        pg = Database(cleanup, POSTGRES)
        mysql = Database(cleanup, MYSQL)
        pg.setup(["identity", "throttle", "registration_identity"])
        mysql.setup(["identity", "throttle", "registration_identity"])
        for settings in ({"ONTOLOGY_METADATA_DB_DRIVER": "postgresql",
                          "ONTOLOGY_METADATA_POSTGRES_DSN": pg.dsn("identity")},
                         {"ONTOLOGY_MYSQL_DSN": mysql.dsn("identity")}):
            result = subprocess.run(["go", "-C", "services/metadata", "run", "./cmd/server", "-migrate"],
                                    env=isolated_environment(settings), cwd=ROOT, capture_output=True, timeout=120)
            if result.returncode:
                raise RuntimeError("explicit identity database setup failed")
        required = ["Test"+driver+name for driver in ("MySQL", "PostgreSQL") for name in IDENTITY_CASES]
        opa_url = start_opa(cleanup)
        env = isolated_environment({"IDENTITY_TEST_DSN": mysql.dsn("identity"),
                                    "IDENTITY_BROWSER_MYSQL_TEST_DSN": mysql.dsn("identity"),
                                    "IDENTITY_THROTTLE_TEST_DSN": mysql.dsn("throttle"),
                                    "IDENTITY_QUOTA_TEST_DSN": mysql.dsn("registration_identity"),
                                    "IDENTITY_TEST_OPA_URL": opa_url,
                                    "IDENTITY_POSTGRES_THROTTLE_TEST_DSN": pg.dsn("throttle"),
                                    "IDENTITY_POSTGRES_QUOTA_TEST_DSN": pg.dsn("registration_identity"),
                                    "IDENTITY_POSTGRES_TEST_DSN": pg.dsn("identity")})
        result = subprocess.run(["go", "-C", "services/metadata", "test", "-json", "-count=1", "-timeout=3m",
                                 "./identity"],
                                cwd=ROOT, env=env, capture_output=True, encoding="utf-8", timeout=240)
        verify((json.loads(line) for line in result.stdout.splitlines()), required, False)
        if result.returncode:
            raise RuntimeError("identity tests failed")


def postgres_workflow_suite():
    require_local([POSTGRES, OPA])
    with ExitStack() as cleanup:
        pg = Database(cleanup, POSTGRES)
        services = ("metadata", "data", "execution")
        pg.setup(["allpg_"+service for service in services])
        settings = {"ONTOLOGY_TEST_ALLPG_"+service.upper()+"_DSN": pg.dsn("allpg_"+service)
                    for service in services}
        settings["ONTOLOGY_TEST_OPA_URL"] = start_opa(cleanup)
        root = "TestPostgreSQLThreeServiceWorkflow"
        required = [root, root+"/PublishRollbackAndQueue", root+"/ResumeQueuedJob", root+"/ReopenAndReplay"]
        result = subprocess.run(["go", "-C", "tests/integration", "test", "-json", "-count=1",
                                 "-timeout=3m", "-run", "^"+root+"$", "."],
                                cwd=ROOT, env=isolated_environment(settings), capture_output=True,
                                encoding="utf-8", timeout=240)
        verify((json.loads(line) for line in result.stdout.splitlines()), required, False)
        if result.returncode:
            raise RuntimeError("PostgreSQL three-service workflow failed")


def execution_suite(go_image, http_driver="both"):
    python_image, node_image = "python:3.12-alpine", "node:22-alpine"
    require_local([MYSQL, POSTGRES, OPA, python_image, node_image, go_image])
    with ExitStack() as cleanup:
        temp = Path(cleanup.enter_context(tempfile.TemporaryDirectory()))
        binary = str(temp / ("execution.exe" if os.name == "nt" else "execution"))
        subprocess.run(["go", "-C", "services/execution", "build", "-o", binary, "./cmd/server"],
                       cwd=ROOT, env=isolated_environment({}), timeout=240, check=True)
        pg = Database(cleanup, POSTGRES)
        mysql = Database(cleanup, MYSQL)
        pg.setup(["execution", "module"])
        mysql.setup(["metadata", "data", "module", "execution", "metadata_mysql", "data_mysql"])
        # A fresh store must not acquire control tables on a normal API start.
        boot = isolated_environment({
            "ONTOLOGY_EXECUTION_DB_DRIVER": "postgresql",
            "ONTOLOGY_EXECUTION_POSTGRES_DSN": pg.dsn("execution"),
            "ONTOLOGY_LISTEN": "127.0.0.1:0", "ONTOLOGY_EXECUTION_ISOLATION": "trusted",
            "ONTOLOGY_METADATA_URL": "http://127.0.0.1:1", "ONTOLOGY_SERVICE_TOKEN": secrets.token_hex(32),
        })
        result = subprocess.run([binary, "-mode=api"], env=boot, capture_output=True, timeout=20)
        if not result.returncode or "请检查显式迁移".encode() not in result.stderr:
            raise RuntimeError("expected a missing Execution migration on first startup")
        def count(query):
            return pg.sql("\\connect security_execution\n"+query).splitlines()[-1]
        if count("SELECT count(*) FROM pg_tables WHERE schemaname='public';") != "0":
            raise RuntimeError("Execution startup modified an empty database")
        for _ in range(2):
            result = subprocess.run([binary, "-migrate"], env=boot, capture_output=True, timeout=30)
            if result.returncode or count("SELECT count(*) FROM af_storage_migrations "
                                          "WHERE service='execution' AND status='succeeded';") != "13":
                raise RuntimeError("Execution explicit migration did not complete")
        print("startup_tables=0 explicit_migrations=13 replays=1", flush=True)

        def run_group(directory, settings, flags, required):
            result = subprocess.run(["go", "-C", directory, "test", "-json", "-count=1",
                                     "-timeout=7m", *flags, "."], cwd=ROOT,
                                    env=isolated_environment(settings), capture_output=True,
                                    encoding="utf-8", timeout=480)
            verify((json.loads(line) for line in result.stdout.splitlines()), required, False)
            if result.returncode:
                raise RuntimeError(directory+" tests failed")

        cases = ["Test"+driver+name for driver in ("MySQL", "PostgreSQL")
                 for name in ("JobLifecycle", "ExecutionDurabilityIsolationAndConcurrentClaim")]
        cases.append("TestPostgreSQLExecutionProjection")
        run_group("services/execution", {"EXECUTION_TEST_DSN": mysql.dsn("module"),
                                        "EXECUTION_POSTGRES_TEST_DSN": pg.dsn("module")},
                  ["-run", "^("+"|".join(cases)+")$"], cases)
        opa_url = start_opa(cleanup)
        parts = ["CallableFieldMigration", "ScheduleLifecycle", "LifecycleCompute",
                 "CalendarSchedule", "DelegatedSchedule", "RecordMutationCompute", "SplitExecutionProcesses"]
        for prefix, suffix, key, db in (
                ("PostgreSQL", "", "ONTOLOGY_TEST_EXECUTION_POSTGRES_DSN", pg),
                ("", "_mysql", "ONTOLOGY_TEST_EXECUTION_DSN", mysql)):
            if http_driver != "both" and http_driver != ("mysql" if db.mysql else "postgresql"):
                continue
            root = "Test"+prefix+"CallableExecutionSessionsAndOPAEndToEnd"
            print("running", root, flush=True)
            run_group("tests/integration", {
                "ONTOLOGY_TEST_METADATA_DSN": mysql.dsn("metadata"+suffix),
                "ONTOLOGY_TEST_DATA_DSN": mysql.dsn("data"+suffix),
                key: db.dsn("execution"),
                "ONTOLOGY_TEST_OPA_URL": opa_url,
                "ONTOLOGY_PYTHON_IMAGE": python_image, "ONTOLOGY_JAVASCRIPT_IMAGE": node_image,
                "ONTOLOGY_GO_IMAGE": go_image, "ONTOLOGY_TEST_EXECUTION_BINARY": binary,
                "EXECUTION_TEST_DOCKER": "1", "ONTOLOGY_TEST_WORKER_CAPACITY": "1",
            }, ["-run", "^"+root+"$", "-skip", "^"+root+"$/^SplitExecutionProcesses$/"
                "^(SteadyWorkerSoak|SustainedWorkerQueue|MultiTenantWorkerQueue)$"],
                [root, root+"/SplitExecutionProcesses/MultiWorkerQueue", *[root+"/"+p for p in parts]])


LIFECYCLE_REPEAT = ["Test"+driver+"LifecycleComputeRetry/"+case
                    for driver in ("MySQL", "PostgreSQL")
                    for case in ("IneligibleAndExpired", "ConcurrentActorRetry")]


ROUTING_REPEAT = APPROVAL_ROUTES + ["Test"+driver+"LifecycleRoutingPlatform/ConcurrentTransitions"
                                    for driver in ("MySQL", "PostgreSQL")]


APPROVAL_REPEAT = ["Test"+driver+case for driver in ("MySQL", "PostgreSQL") for case in (
    "AnyApprovalConcurrentDecisions", "ApprovalDelegationExpiryAtomicityAndReminder", "ApprovalTransferReceiptsAndAudit")]


FILE_RACE_REPEAT = ["TestPlatformPropertyFileRace/"+driver for driver in ("mysql", "postgresql")]


def routing_status(test, line):
    if test in FILE_RACE_REPEAT:
        conflict = re.fullmatch(r"property_files_race_test[.]go:[0-9]+: (concurrent replacements returned HTTP [1-5][0-9]{2} and [1-5][0-9]{2}, want one 204 and one 412)", line)
        return conflict[1] if conflict else None
    if test in ("TestMySQLApprovalDelegationExpiryAtomicityAndReminder", "TestPostgreSQLApprovalDelegationExpiryAtomicityAndReminder"):
        conflict = re.fullmatch(r"approval_delegation_mysql_test[.]go:[0-9]+: (conflicting delegation/decision returned [1-5][0-9]{2} and [1-5][0-9]{2})", line)
        return conflict[1] if conflict else None
    if test not in ROUTING_REPEAT:
        return None
    match = re.fullmatch(r"lifecycle_routing_(?:mysql|platform)_test[.]go:[0-9]+: "
                         r"(concurrent route: map\[[1-5][0-9]{2}:[12](?: [1-5][0-9]{2}:1)?\]|"
                         r"concurrent routing returned \[[1-5][0-9]{2} [1-5][0-9]{2}\])", line)
    return match[1] if match else None


def lifecycle_repeat_metrics(events, required=LIFECYCLE_REPEAT):
    # Parent tests passing does not prove every required subtest ran 20 times.
    samples = {name: [] for name in required}
    elapsed = None
    for event in events:
        status = routing_status(event.get("Test"), event.get("Output", "").strip())
        if status:
            print(event["Test"], status, flush=True)
        if event["Action"] in ("fail", "skip"):
            raise RuntimeError("repeat test failed or skipped: " + str(event.get("Test", "package")))
        if event["Action"] == "pass":
            name = event.get("Test")
            if name in samples:
                samples[name].append(event["Elapsed"])
            elif not name:
                elapsed = event["Elapsed"]
    if elapsed is None or any(len(times) != 20 for times in samples.values()):
        raise RuntimeError("missing test repetitions")
    for name, times in samples.items():
        times.sort()
        print(f"{name} count=20 median={(times[9]+times[10])/2:.3f}s p95={times[18]:.3f}s max={times[19]:.3f}s")
    print(f"package_time={elapsed:.3f}s")


def lifecycle_repeat_suite(suite="data-lifecycle-repeat"):
    with ExitStack() as cleanup:
        settings = fixtures(cleanup, "data-lifecycle")
        pattern = "^Test(MySQL|PostgreSQL)LifecycleComputeRetry$/^(IneligibleAndExpired|ConcurrentActorRetry)$"
        required = LIFECYCLE_REPEAT
        if suite == "data-routing-repeat":
            required = ROUTING_REPEAT
            pattern = "^Test(MySQL|PostgreSQL)LifecycleRouting(PrecisionDefaultAndRollback|Platform)$/^ConcurrentTransitions$"
        elif suite == "data-files-repeat":
            required = FILE_RACE_REPEAT
            pattern = "^TestPlatformPropertyFileRace$"
        elif suite == "data-approvals-repeat":
            required = APPROVAL_REPEAT
            pattern = "^(" + "|".join(required) + ")$"
        result = subprocess.run(["go", "-C", "services/data", "test", "-json", "-count=20",
                                 "-timeout=3m", "-run", pattern, "."], cwd=ROOT,
                                env=isolated_environment(settings), encoding="utf-8", capture_output=True, timeout=230)
        lifecycle_repeat_metrics((json.loads(line) for line in result.stdout.splitlines()),
                                 required)
        if result.returncode:
            raise RuntimeError("lifecycle test process failed")


def readiness_metrics(output):
    values = {}
    for line in output.splitlines():
        match = re.fullmatch(r"BenchmarkDataReadiness/(mysql|postgresql)(?:-\d+)?\s+500\s+[0-9.]+ ns/op"
                             r"\s+(\d+) p50-ns\s+(\d+) p95-ns\s+(\d+) p99-ns\s*", line)
        if match:
            driver = match[1]
            ranks = [int(v) for v in match.groups()[1:]]
            if driver in values or ranks[0] <= 0 or ranks != sorted(ranks):
                raise RuntimeError("invalid readiness percentiles")
            values[driver] = ranks
    if set(values) != {"mysql", "postgresql"}:
        raise RuntimeError("missing readiness benchmark samples")
    return values


def readiness_benchmark():
    with ExitStack() as cleanup:
        settings = fixtures(cleanup, "data-reads")
        result = subprocess.run(["go", "-C", "services/data", "test", "-run=^$", "-count=1",
                                 "-bench=^BenchmarkDataReadiness$", "-benchtime=500x", "-timeout=3m", "."],
                                cwd=ROOT, env=isolated_environment(settings), encoding="utf-8",
                                capture_output=True, timeout=230)
        if result.returncode:
            raise RuntimeError("readiness benchmark failed")
        for driver, (p50, p95, p99) in readiness_metrics(result.stdout).items():
            print(f"{driver} samples=500 p50_ns={p50} p95_ns={p95} p99_ns={p99}")


def quality_latency_metrics(events):
    return page_latency_metrics(events, "quality", "TestDataQualityPageLatency", "rows=100 issues=15", ("",))


def subtype_latency_metrics(events):
    return page_latency_metrics(events, "subtype", "TestDataSubtypeLatency", "rows=120", ("/page", "/aggregate"))


def semantic_latency_metrics(events):
    return page_latency_metrics(events, "semantic", "TestDataSemanticLatency", "rows=40 visible=32",
                                ("/semantic", "/hybrid", "/answer"))


def fulltext_latency_metrics(events):
    return page_latency_metrics(events, "fulltext", "TestDataFulltextLatency", "rows=120 page=25", ("",))


def projection_latency_metrics(events):
    return page_latency_metrics(events, "projection", "TestDataProjectionLatency", "rows=120 page=50", ("",))


def process_latency_metrics(events):
    return page_latency_metrics(events, "process", "TestDataServerProcess", "rows=1", ("",),
                                drivers=("MySQL", "PostgreSQL"), source="data_server_process_test.go")


def page_latency_metrics(events, kind, root, fixture, modes, drivers=("mysql", "postgresql"), source=None):
    source = re.escape(source or kind+"_latency_test.go")
    samples = {}
    passed = set()
    for event in events:
        if event["Action"] in ("skip", "fail"):
            raise RuntimeError(f"{kind} latency sample failed or skipped")
        name = event.get("Test", "")
        if event["Action"] == "pass":
            passed.add(name)
        match = re.fullmatch(rf"{source}:\d+: samples=100 {fixture} "
                             r"p50_ns=(\d+) p95_ns=(\d+) p99_ns=(\d+)", event.get("Output", "").strip())
        if match:
            ranks = [int(x) for x in match.groups()]
            if name in samples or ranks[0] <= 0 or ranks != sorted(ranks):
                raise RuntimeError(f"invalid {kind} latency samples")
            samples[name] = ranks
    required = {root+"/"+driver+mode for driver in drivers for mode in modes}
    if set(samples) != required or not required.issubset(passed):
        raise RuntimeError(f"missing {kind} latency samples")
    return samples


def mapped_links_latency_metrics(events):
    return page_latency_metrics(events, "mapped_links", "TestDataMappedLinksLatency",
                                "edges=120 page=25", ("/mysql", "/postgresql"))


def cross_source_links_latency_metrics(events):
    return page_latency_metrics(events, "cross_source_links", "TestDataCrossSourceLinksLatency",
                                "edges=120 page=25", ("/source_edges", "/target_edges"))


def mapped_fulltext_latency_metrics(events):
    return page_latency_metrics(events, "mapped_fulltext", "TestDataMappedFulltextLatency",
                                "rows=120 page=25", ("/forward", "/reverse"))


def page_latency_suite(suite):
    tag, test, fixture, metrics = {
        "data-quality-latency": ("qualitybench", "TestDataQualityPageLatency", "rows=100 issues=15", quality_latency_metrics),
        "data-subtype-latency": ("subtypebench", "TestDataSubtypeLatency", "rows=120", subtype_latency_metrics),
        "data-mapped-fulltext-latency": ("mappedfulltextbench", "TestDataMappedFulltextLatency", "rows=120 page=25", mapped_fulltext_latency_metrics),
        "data-cross-links-latency": ("crosslinksbench", "TestDataCrossSourceLinksLatency", "edges=120 page=25", cross_source_links_latency_metrics),
        "data-mapped-links-latency": ("mappedlinksbench", "TestDataMappedLinksLatency", "edges=120 page=25", mapped_links_latency_metrics),
        "data-semantic-latency": ("semanticbench", "TestDataSemanticLatency", "rows=40 visible=32", semantic_latency_metrics),
        "data-fulltext-latency": ("fulltextbench", "TestDataFulltextLatency", "rows=120 page=25", fulltext_latency_metrics),
        "data-projection-latency": ("projectionbench", "TestDataProjectionLatency", "rows=120 page=50", projection_latency_metrics),
    }[suite]
    with ExitStack() as cleanup:
        settings = fixtures(cleanup, "data-registry" if tag in ("projectionbench", "mappedlinksbench", "crosslinksbench", "mappedfulltextbench") else "data-reads")
        result = subprocess.run(["go", "-C", "services/data", "test", "-tags="+tag, "-json",
                                 "-run=^"+test+"$", "-count=1", "-timeout=3m", "."], cwd=ROOT,
                                env=isolated_environment(settings), encoding="utf-8", capture_output=True, timeout=230)
        events = [json.loads(line) for line in result.stdout.splitlines()]
        samples = metrics(events)
        if result.returncode:
            raise RuntimeError(f"{test} failed")
        for name, (p50, p95, p99) in samples.items():
            print(f"{name.split('/', 1)[1]} samples=100 {fixture} p50_ns={p50} p95_ns={p95} p99_ns={p99}")


def run(suite, model_root, go_image, http_driver="both"):
    if suite in ("data-quality-latency", "data-subtype-latency", "data-projection-latency", "data-fulltext-latency", "data-semantic-latency", "data-mapped-links-latency", "data-cross-links-latency", "data-mapped-fulltext-latency"):
        return page_latency_suite(suite)
    if suite == "data-readiness-latency":
        return readiness_benchmark()
    if suite in ("data-lifecycle-repeat", "data-routing-repeat", "data-approvals-repeat", "data-files-repeat"):
        return lifecycle_repeat_suite(suite)
    if suite == "data-files-http":
        return managed_workflow_http_suite(["PropertyFiles"])
    if suite == "data-collaboration-http":
        return managed_workflow_http_suite(["RecordCollaboration", "RecordCommentReplies"])
    if suite == "data-lifecycle-http":
        return managed_workflow_http_suite(["GroupStageApprovals", "ConditionalLifecycle"])
    if suite == "data-queue-http":
        return queue_http_suite()
    if suite == "data-process":
        return data_process_suite()
    if suite == "data-migration":
        return data_migration_suite()
    if suite == "identity":
        return identity_suite()
    if suite == "metadata":
        return metadata_suite()
    if suite == "postgres-workflow":
        return postgres_workflow_suite()
    if suite == "execution":
        return execution_suite(go_image, http_driver)
    if suite == "storage":
        return storage_suite()
    required, flag, pattern = selection(suite)
    with ExitStack() as cleanup:
        if suite in ("data-managed", "data-addition", "data-alteration", "data-retirement"):
            require_local([POSTGRES])
            pg = Database(cleanup, POSTGRES)
            pg.setup(["registry"])
            settings = migrate_data_platform(pg)
        elif suite in ("models", "recovery"):
            require_local([MYSQL])
            settings = {}
            if suite == "models":
                from data_test_models import local_models
                settings = local_models(cleanup, model_root)
            mysql = Database(cleanup, MYSQL)
            mysql.setup(["platform"])
            settings["MYSQL_TEST_DSN"] = mysql.dsn("platform")
        else:
            settings = fixtures(cleanup, suite)
        if suite in ("data-mapped-command", "regression"):
            settings["ONTOLOGY_TEST_DATA_BINARY"] = build_data_binary(cleanup)
        if suite in ("data-snapshot-worker", "regression"):
            # Only the disposable databases are eligible for global queue polling.
            settings["DATA_TEST_SNAPSHOT_WORKER"] = "1"
        if suite in ("data-approvals", "regression"):
            settings["DATA_TEST_APPROVAL_REMINDER"] = "1"
        if suite in ("data-lifecycle", "regression"):
            settings["DATA_TEST_LIFECYCLE_NOTICE"] = "1"
        if suite in ("data-lifecycle-compute", "regression"):
            settings["DATA_TEST_LIFECYCLE_WORKER"] = "1"
        if suite in ("data-csv", "data-mapped-csv", "regression"):
            settings["DATA_TEST_CSV_WORKER"] = "1"
        env = isolated_environment(settings)
        result = subprocess.run(["go", "-C", "services/data", "test", "-json", "-count=1",
                                 "-timeout=15m" if suite == "regression" else "-timeout=12m", flag, pattern, "."],
                                env=env, cwd=ROOT, encoding="utf-8", capture_output=True, timeout=1020 if suite == "regression" else 900)
        verify((json.loads(line) for line in result.stdout.splitlines()), required, suite in ("capacity", "data-cross-links-capacity"))
        if result.returncode:
            raise RuntimeError("Data test process failed")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("suite", choices=("data-mapped-fulltext", "data-mapped-fulltext-latency", "data-cross-links-capacity", "data-cross-links", "data-cross-links-latency", "data-mapped-links-latency", "data-mapped-links", "data-semantic", "data-semantic-latency", "data-fulltext", "data-fulltext-latency", "data-projection-latency", "data-projection", "data-mapped-command", "data-runtime", "data-process", "data-subtype-latency", "data-inheritance", "data-quality-latency", "data-quality", "data-readiness-latency", "data-capabilities", "data-definition-lifecycle", "data-mapped-csv", "data-mapped", "data-files-http", "data-files-repeat", "data-files", "data-retirement", "data-approvals-repeat", "data-approvals", "data-routing-repeat", "data-routing", "data-lifecycle-repeat", "data-lifecycle-http", "data-lifecycle", "data-lifecycle-compute", "data-collaboration-http", "data-collaboration", "data-queue-http", "data-csv", "data-snapshot-worker", "data-alteration", "data-addition", "data-cascade", "data-composition", "data-transactions", "data-edges", "data-relations", "data-writes", "data-reads", "data-managed", "data-saved", "data-registry", "data-migration", "identity", "metadata", "execution", "postgres-workflow", "storage", "sources", "regression", "capacity", "models", "recovery"))
    parser.add_argument("--execution-http-driver", choices=("both", "mysql", "postgresql"), default="both",
                        help="Execution HTTP tests only. The module tests always check both databases.")
    parser.add_argument("--go-image", default="agentforge-go:1.26.10")
    parser.add_argument("--model-root", type=Path, default=ROOT/".cache"/"semantic-models")
    try:
        args = parser.parse_args()
        run(args.suite, args.model_root, args.go_image, args.execution_http_driver)
    except (RuntimeError, subprocess.TimeoutExpired, ValueError, OSError) as error:
        sys.exit(str(error))
