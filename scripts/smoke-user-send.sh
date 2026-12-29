#!/usr/bin/env bash
set -euo pipefail

api=${1:?Pass the disposable server /v1 URL}
tenant=(-H "Authorization: Bearer ${PUSHBOY_SMOKE_KEY:?Set the first tenant backend key}")
other=(-H "Authorization: Bearer ${PUSHBOY_SMOKE_OTHER_KEY:?Set the second tenant backend key}")

expect_status() {
  local expected=$1
  local method=$2
  local path=$3
  shift 3
  local actual
  actual=$(curl -sS -o /dev/null -w '%{http_code}' -X "$method" "$api/$path" "$@")
  if [[ $actual != "$expected" ]]; then
    echo "$method $path returned HTTP $actual (expected $expected)" >&2
    return 1
  fi
}

request_id=$(uuidgen | tr '[:upper:]' '[:lower:]')
create=$(jq -nc --arg id "$request_id" '{requestId:$id,identity:{namespace:"smoke",externalId:$id}}')
uid=$(curl -fsS "${tenant[@]}" --json "$create" "$api/users" | jq -er 'select(.kind == "identified") | .uid | strings | select(length > 0)')
other_uid=$(curl -fsS "${other[@]}" --json "$create" "$api/users" | jq -er 'select(.kind == "identified") | .uid | strings | select(length > 0)')
[[ "$uid" != "$other_uid" ]]
curl -fsS "${tenant[@]}" --json "$create" "$api/users" | jq -e --arg uid "$uid" '.uid == $uid' >/dev/null
curl -fsS "${tenant[@]}" "$api/users/$uid" | jq -e --arg uid "$uid" '.uid == $uid and .kind == "identified"' >/dev/null
curl -fsS "${tenant[@]}" "$api/users/$uid/tokens" | jq -e '. == []' >/dev/null
expect_status 404 GET "users/$uid/tokens" "${other[@]}"

installation_id=$(uuidgen | tr '[:upper:]' '[:lower:]')
device="devices/$installation_id"
expect_status 201 PUT "$device" "${tenant[@]}" --json '{"os":"iOS"}'
anonymous_uid=$(curl -fsS "${tenant[@]}" -X PUT --json '{}' "$api/$device" |
  jq -er --arg id "$installation_id" 'select(.id == $id and .ownershipVersion == 1) | .uid | strings')
[[ "$anonymous_uid" != "$uid" ]]

identify=$(jq -nc --arg id "$request_id" '
  {operationId:$id,expectedOwnershipVersion:1,identity:{namespace:"smoke",externalId:$id}}
')
expect_status 404 POST "$device/identify" "${other[@]}" --json "$identify"
for _ in 1 2; do
  curl -fsS "${tenant[@]}" --json "$identify" "$api/$device/identify" |
    jq -e --arg uid "$uid" '.uid == $uid and .ownershipVersion == 2' >/dev/null
done

logout_id=$(uuidgen | tr '[:upper:]' '[:lower:]')
logout=$(jq -nc --arg id "$logout_id" '{operationId:$id,expectedOwnershipVersion:2}')
logout_uid=$(curl -fsS "${tenant[@]}" --json "$logout" "$api/$device/logout" |
  jq -er 'select(.ownershipVersion == 3) | .uid | strings')
[[ "$logout_uid" != "$uid" && "$logout_uid" != "$anonymous_uid" ]]
curl -fsS "${tenant[@]}" --json "$logout" "$api/$device/logout" |
  jq -e --arg uid "$logout_uid" '.uid == $uid and .ownershipVersion == 3' >/dev/null
curl -fsS "${tenant[@]}" "$api/users/$logout_uid" | jq -e '.kind == "anonymous"' >/dev/null
expect_status 409 POST "$device/identify" "${tenant[@]}" --json "$identify"

topic="smoke-$request_id"
for app in A B; do
  name="Smoke $app $request_id"
  key=("${tenant[@]}")
  if [[ $app == B ]]; then
    key=("${other[@]}")
  fi
  create_topic=$(jq -nc --arg id "$topic" --arg name "$name" '{id:$id,name:$name}')
  curl -fsS "${key[@]}" --json "$create_topic" "$api/topics" |
    jq -e --arg id "$topic" --arg name "$name" '.ID == $id and .Name == $name and .NormalSubscriberCount == 0' >/dev/null
done
curl -fsS "${tenant[@]}" "$api/topics/$topic" | jq -e --arg name "Smoke A $request_id" '.Name == $name' >/dev/null
curl -fsS "${other[@]}" "$api/topics/$topic" | jq -e --arg name "Smoke B $request_id" '.Name == $name' >/dev/null
expect_status 401 GET topics

membership="users/$uid/topics/$topic"
expect_status 204 PUT "$membership" "${tenant[@]}"
expect_status 404 DELETE "$membership" "${other[@]}"
expect_status 204 DELETE "$membership?lane=liveActivity" "${tenant[@]}"
curl -fsS "${tenant[@]}" "$api/topics/$topic" | jq -e '.NormalSubscriberCount == 1' >/dev/null
curl -fsS "${tenant[@]}" "$api/users/$uid/topics" |
  jq -e --arg topic "$topic" 'any(.[]; .topicId == $topic and .normalSubscribedAt != null and .liveActivitySubscribedAt == null)' >/dev/null

channel="live-activity/channels/$topic"
expect_status 401 GET "$channel"
expect_status 404 GET "$channel" "${tenant[@]}"
expect_status 400 PUT "$channel" "${tenant[@]}" --json '{"public":false}'

payload='{"title":"Pushboy HTTP smoke check"}'
job=$(curl -fsS "${tenant[@]}" --json "$payload" "$api/users/$uid/send" | jq -er 'select(.status == "queued" and .job_status == "QUEUED" and .notification_id == .job_id) | .job_id | strings | select(length > 0)')
for ((attempt=0; attempt<30; attempt++)); do
  state=$(curl -fsS "${tenant[@]}" "$api/notifications/$job")
  if jq -e '.Status == "COMPLETED"' <<<"$state" >/dev/null; then
    break
  fi
  sleep 1
done
jq -e --arg uid "$uid" --arg job "$job" '.UserID == $uid and .ID == $job and .NotificationID == $job and .Status == "COMPLETED" and .TotalCount == 0 and .Coverage == "complete" and .PendingCount == 0 and .SuccessCount == 0 and .FailureCount == 0' <<<"$state" >/dev/null
curl -fsS "${tenant[@]}" "$api/notifications/$job/receipts" | jq -e '.items == [] and .has_more == false' >/dev/null
curl -fsS "${tenant[@]}" "$api/users/$uid/notifications" |
  jq -e --arg job "$job" 'any(.items[]; .ID == $job and .Coverage == "complete" and .PendingCount == 0)' >/dev/null

for path in "users/$uid" "users/$uid/notifications" "notifications/$job" "notifications/$job/receipts"; do
  expect_status 404 GET "$path" "${other[@]}"
done
expect_status 401 GET "notifications/$job"
expect_status 404 POST "users/$uid/send" "${other[@]}" --json "$payload"
expect_status 404 DELETE "users/$uid" "${other[@]}"
expect_status 204 DELETE "users/$uid" "${tenant[@]}"
expect_status 204 DELETE "users/$uid" "${tenant[@]}"
expect_status 404 DELETE "users/$uid" "${other[@]}"
expect_status 404 GET "users/$uid" "${tenant[@]}"
curl -fsS "${tenant[@]}" "$api/topics/$topic" | jq -e '.NormalSubscriberCount == 0' >/dev/null
expect_status 404 GET "users/$uid/notifications" "${tenant[@]}"
expect_status 404 POST "users/$uid/send" "${tenant[@]}" --json "$payload"
curl -fsS "${tenant[@]}" "$api/notifications/$job" |
  jq -e --arg uid "$uid" '.UserID == $uid and .Status == "COMPLETED" and .TotalCount == 0 and .Coverage == "complete" and .PendingCount == 0 and .SuccessCount == 0 and .FailureCount == 0 and has("Payload") and .Payload == null' >/dev/null
curl -fsS "${tenant[@]}" "$api/notifications/$job/receipts" | jq -e '.items == [] and .has_more == false' >/dev/null
curl -fsS "${tenant[@]}" --json "$create" "$api/users" |
  jq -e --arg uid "$uid" '.kind == "identified" and (.uid | type == "string" and length > 0) and .uid != $uid' >/dev/null
curl -fsS "${other[@]}" --json "$create" "$api/users" | jq -e --arg uid "$other_uid" '.uid == $uid' >/dev/null
echo "Verified tenant-scoped users, installation ownership, topics, account deletion, and retained notification history."
