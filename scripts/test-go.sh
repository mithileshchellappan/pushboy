#!/usr/bin/env bash
set -euo pipefail

: "${PUSHBOY_TEST_DATABASE_URL:?set PUSHBOY_TEST_DATABASE_URL to a disposable PostgreSQL database}"
DATABASE_URL="$PUSHBOY_TEST_DATABASE_URL" go run ./cmd/pushboy migrate
results=$(mktemp)
trap 'rm -f "$results"' EXIT

run_go_tests() {
  go test -json -count=1 "$@" ./... | tee "$results" | jq -j '.Output // empty'
  if ! jq -es '. as $events |
      all([
        ["storage", "TestPostgresLegacyPublishJob"],
        ["storage", "TestPostgresAdminOperatorMigration"],
        ["storage", "TestPostgresLegacyUpgradeToLatest/empty"],
        ["storage", "TestPostgresLegacyUpgradeToLatest/populated"],
        ["storage", "TestPostgresResourceConsolidation/from-16"],
        ["storage", "TestPostgresResourceConsolidation/from-25"],
        ["storage", "TestPostgresUserPushRegistrationInvalidationWaitsForOwnership"],
        ["storage", "TestPostgresTenantTopicPublishMigration"],
        ["storage", "TestPostgresTopicSubscriberCountMigration"],
        ["storage", "TestPostgresTenantTopicSnapshotPageRecovery"],
        ["storage", "TestPostgresTopicPushPageRollback"],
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
        ["server", "TestTenantLiveActivityRegistrationHTTP"]
      ][]; . as [$package, $test] |
        any($events[]; .Action == "pass" and
          .Package == ("github.com/mithileshchellappan/pushboy/internal/" + $package) and
          .Test == $test))' "$results" > /dev/null; then
    echo "::error::Required PostgreSQL integration test did not pass"
    return 1
  fi
}

run_go_tests
run_go_tests -race
