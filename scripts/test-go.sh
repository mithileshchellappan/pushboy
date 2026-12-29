#!/usr/bin/env bash
set -euo pipefail

: "${PUSHBOY_TEST_DATABASE_URL:?set PUSHBOY_TEST_DATABASE_URL to a disposable PostgreSQL database}"
DATABASE_URL="$PUSHBOY_TEST_DATABASE_URL" go run ./cmd/pushboy migrate
results=$(mktemp)
trap 'rm -f "$results"' EXIT

run_go_tests() {
  local failed=0
  go test -json -count=1 "$@" ./... | tee "$results" | jq -j '.Output // empty' || failed=1
  jq -ers '
    reduce (.[] | select(.Test and (.Action == "pass" or .Action == "skip" or .Action == "fail"))) as $event
      ({}; .[$event.Package + "/" + $event.Test] = $event.Action) | . as $results |
      [
        ["storage", "TestPostgresLegacyPublishJob"],
        ["storage", "TestPostgresAdminOperatorMigration"],
        ["storage", "TestPostgresLegacyUpgradeToLatest/empty"],
        ["storage", "TestPostgresLegacyUpgradeToLatest/populated"],
        ["storage", "TestPostgresResourceConsolidation/from-16"],
        ["storage", "TestPostgresResourceConsolidation/from-25"],
        ["storage", "TestPostgresUserPushRegistrationInvalidationWaitsForOwnership"],
        ["storage", "TestPostgresTenantTopicPublishMigration"],
        ["storage", "TestPostgresTopicSubscriberCountMigration"],
        ["storage", "TestPostgresTenantLiveActivityRegistrationMigration"],
        ["storage", "TestPostgresPrivateLAMigrationPreservesLegacyAssociation"],
        ["storage", "TestPostgresPrivateLAOwnershipAndLateOutcomes"],
        ["storage", "TestPostgresPrivateLAAPNSBindingAndAdmission"],
        ["storage", "TestPostgresPrivateLAFCMTopicMembershipAndEndpointReuse"],
        ["server", "TestTenantUserSendIsolation"],
        ["server", "TestTenantTopicPublish"],
        ["server", "TestTenantTopicCRUD"],
        ["server", "TestTenantServerKeyManagement"],
        ["server", "TestOperatorAdminHTTP"],
        ["server", "TestTenantLiveActivityChannelHTTP"],
        ["server", "TestTenantLiveActivityRegistrationHTTP"],
        ["server", "TestPushProcessCrashRecovery"],
        ["apns", "TestAPNsLostReplyOrDialRefusalPreserveDefinitiveOutcome/lost_reply"],
        ["fcm", "TestFCMLostReplyDoesNotRetryOrLoseUncertainty"],
        ["workers", "TestPlanTenantPushPublicationFailuresStayRecoverable"],
        ["workers", "TestBatchRenewsWhileBackpressuredAndStopsOnLeaseLoss"],
        ["workers", "TestDispatchTenantPushRecoversAmbiguousClaimAndOutcomeWrite/reservation_reply_lost"],
        ["storage", "TestPostgresPushSkippedWindowCommitReplyLost"],
        ["storage", "TestPostgresPushRecoveryLimitsDistinctJobs"],
        ["storage", "TestPostgresGetScheduledJobsLimitsBatchSize"],
        ["storage", "TestPostgresTenantPushAdmissionWaitsForConcurrentChanges/sibling_failed"],
        ["fcm", "TestFCMExpiryWaitingForCapacity"],
        ["fcm", "TestFCMExpiryWaitingForRefresh"],
        ["workers", "TestShutdownDrainsKnownPushResultAfterLostReply"],
        ["workers", "TestDurablePushRetryBudget"],
        ["workers", "TestDispatchTenantPushRecoversAmbiguousClaimAndOutcomeWrite/driver_disconnect"],
        ["workers", "TestDispatchTenantPushRecoversAmbiguousClaimAndOutcomeWrite/temporary_DNS_and_aborted_connection"],
        ["workers", "TestDispatchTenantPushRecoversAmbiguousClaimAndOutcomeWrite/temporary_loss_of_hostname"],
        ["workers", "TestDispatchTenantPushRecoversAmbiguousClaimAndOutcomeWrite/unclassified_errors"],
        ["workers", "TestDispatchTenantPushDistinguishesKnownFailuresFromUnknown/provider_outcome_unknown"],
        ["scheduler", "TestScheduledPushChecksNextDeadlineAfterPublicationFailure"],
        ["scheduler", "TestHandoffRelayRecordsFailureWhenPublishFails"],
        ["scheduler", "TestSchedulerRecoversExpiredBatchAlongsideActiveTasks"],
        ["storage", "TestPostgresPushRangeRecovery"],
        ["storage", "TestPostgresPushCheckpointUpgradeAndRollback"],
        ["storage", "TestPostgresPushSkippedSelectionAcrossRanges/skipped"],
        ["storage", "TestPostgresPushSkippedSelectionAcrossRanges/lost_window"],
        ["storage", "TestPostgresPushReverseInvalidationOrder"],
        ["storage", "TestPostgresPushAdmittedBeforeExpiry"],
        ["storage", "TestPostgresPushCorruptWindowStops"],
        ["storage", "TestPostgresPushRangeExpiryDuringUserDeletion"],
        ["storage", "TestPostgresTenantPushGuardedInvalidationAndDuplicateClaims"],
        ["storage", "TestPostgresInstallationOwnershipSwitchReplayAndLogout"],
        ["storage", "TestPostgresTenantProviderEncryptionAndRotation"],
        ["storage", "TestPostgresTenantPushCrashRecoveryAndClaimExpiration"],
        ["storage", "TestPostgresPushExpiresAcrossRecovery"],
        ["storage", "TestPostgresPushAdmissionExpiresWaitingForDevice"],
        ["storage", "TestPostgresTenantPushAdmissionWaitsForConcurrentChanges/ownership_changed"],
        ["storage", "TestPostgresTenantPushAdmissionWaitsForConcurrentChanges/credential_rotated"],
        ["storage", "TestPostgresTenantPushAdmissionWaitsForConcurrentChanges/registration_invalidated"]
      ] | map(join("/") as $name |
        ($results["github.com/mithileshchellappan/pushboy/internal/" + $name] // "missing") as $status |
        if $status == "pass" then empty else "::error::Required test \($name): \($status)" end) |
      if length > 0 then .[], false else true end' "$results" || failed=1
  return "$failed"
}

run_go_tests
run_go_tests -race
