package storage

import (
	"errors"
	"testing"
)

func TestTenantTopicMembershipRetryOrderAndTopicDeletion(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenantID := createTenantResourceTestTenant(t, store)
	user, err := store.CreateTenantUser(ctx, tenantID, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, topicID := range []string{"second", "first"} {
		if _, err := store.CreateTenantTopic(ctx, tenantID, topicID, topicID); err != nil {
			t.Fatal(err)
		}
	}

	subscribe := func(topicID string) {
		t.Helper()
		if err := store.SetTenantTopicMembership(ctx, tenantID, user.UID, topicID, TopicMembershipLaneAll, true); err != nil {
			t.Fatalf("subscribe to %s: %v", topicID, err)
		}
	}
	list := func(want int) []TenantTopicMembership {
		t.Helper()
		got, err := store.ListTenantTopicMemberships(ctx, tenantID, user.UID)
		if err != nil || len(got) != want {
			t.Fatalf("memberships = %+v, error = %v, want %d memberships", got, err, want)
		}
		return got
	}

	subscribe("second")
	original := list(1)[0]
	subscribe("second")
	retried := list(1)[0]
	if original.NormalSubscribedAt == nil || original.LiveActivitySubscribedAt == nil ||
		retried.NormalSubscribedAt == nil || !retried.NormalSubscribedAt.Equal(*original.NormalSubscribedAt) ||
		retried.LiveActivitySubscribedAt == nil || !retried.LiveActivitySubscribedAt.Equal(*original.LiveActivitySubscribedAt) {
		t.Fatalf("membership timestamps after retry = %+v, before retry = %+v", retried, original)
	}
	subscribe("first")
	if got := list(2); got[0].TopicID != "first" || got[1].TopicID != "second" {
		t.Fatalf("memberships are out of order: %+v", got)
	}
	if err := store.DeleteTenantTopic(ctx, tenantID, "first"); err != nil {
		t.Fatal(err)
	}
	if got := list(1)[0]; got.TopicID != "second" {
		t.Fatalf("membership after deleting first topic = %+v", got)
	}

	for _, topicID := range []string{"invalid\x00", "invalid\xff"} {
		for _, subscribed := range []bool{false, true} {
			if err := store.SetTenantTopicMembership(ctx, tenantID, user.UID, topicID, TopicMembershipLaneAll, subscribed); !errors.Is(err, Errors.NotFound) {
				t.Fatalf("change invalid topic %q set to %t: %v", topicID, subscribed, err)
			}
		}
	}
}

func TestConcurrentTenantTopicMembershipChangesAndUserDeletion(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenantID := createTenantResourceTestTenant(t, store)
	user, err := store.CreateTenantUser(ctx, tenantID, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTenantTopic(ctx, tenantID, "alerts", "Alerts"); err != nil {
		t.Fatal(err)
	}

	checkCount := func(want int64) {
		t.Helper()
		topic, err := store.GetTenantTopic(ctx, tenantID, "alerts")
		if err != nil || topic.NormalSubscriberCount != want {
			t.Fatalf("subscriber count = %d, want %d: %v", topic.NormalSubscriberCount, want, err)
		}
	}
	for _, subscribed := range []bool{true, false} {
		lanes := []string{TopicMembershipLaneNormal, TopicMembershipLaneLiveActivity}
		results := make([]error, len(lanes))
		runConcurrently(len(lanes), func(i int) {
			results[i] = store.SetTenantTopicMembership(ctx, tenantID, user.UID, "alerts", lanes[i], subscribed)
		})
		for _, err := range results {
			if err != nil {
				t.Fatal(err)
			}
		}
		memberships, err := store.ListTenantTopicMemberships(ctx, tenantID, user.UID)
		if err != nil {
			t.Fatal(err)
		}
		if subscribed {
			checkCount(1)
			if len(memberships) != 1 || memberships[0].NormalSubscribedAt == nil || memberships[0].LiveActivitySubscribedAt == nil {
				t.Fatalf("concurrent subscriptions: %+v", memberships)
			}
		} else if len(memberships) != 0 {
			t.Fatalf("concurrent unsubscriptions: %+v", memberships)
		}
	}

	checkCount(0)
	if err := store.SetTenantTopicMembership(ctx, tenantID, user.UID, "alerts", TopicMembershipLaneNormal, true); err != nil {
		t.Fatal(err)
	}
	checkCount(1)
	var deleteErr, subscribeErr error
	runConcurrently(2, func(i int) {
		if i == 0 {
			deleteErr = store.DeleteTenantUser(ctx, tenantID, user.UID)
		} else {
			subscribeErr = store.SetTenantTopicMembership(ctx, tenantID, user.UID, "alerts", TopicMembershipLaneLiveActivity, true)
		}
	})
	if deleteErr != nil || (subscribeErr != nil && !errors.Is(subscribeErr, Errors.NotFound)) {
		t.Fatalf("concurrent user deletion: delete = %v, subscribe = %v", deleteErr, subscribeErr)
	}
	checkCount(0)
	var count int
	if err := store.db.QueryRowContext(ctx, `
		SELECT count(*) FROM user_topic_subscriptions WHERE tenant_id = $1 AND user_uid = $2
	`, tenantID, user.UID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("memberships after user deletion = %d, error = %v", count, err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenantID, user.UID, "alerts", TopicMembershipLaneAll, true); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("subscribe deleted user: %v", err)
	}
	if _, err := store.ListTenantTopicMemberships(ctx, tenantID, user.UID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("list deleted user memberships: %v", err)
	}
}
