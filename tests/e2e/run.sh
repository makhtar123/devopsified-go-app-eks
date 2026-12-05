#!/usr/bin/env bash
set -euo pipefail

# GitHub Actions owns the Compose lifecycle. Run this script against an already
# running stack to reproduce the same test locally.
base_url=${BASE_URL:-http://localhost:8080}
dashboard_url=${DASHBOARD_URL:-http://localhost:8086}
localstack_url=${LOCALSTACK_URL:-http://localhost:4566}
readiness_timeout=${READINESS_TIMEOUT:-120}
order_timeout=${ORDER_TIMEOUT:-60}

# Use fresh product and customer IDs so a local rerun can reuse its database.
run_id="$(date +%s)-$$"
product_id="e2e-$run_id"
price=19.5

# HTTP requests, JSON assertions, and polling

fail() {
  printf 'E2E failure: %s\n' "$*" >&2
  exit 1
}

request() {
  curl --silent --show-error --fail-with-body --connect-timeout 3 --max-time 8 "$@"
}

api() {
  request -H "Authorization: Bearer $token" "$@"
}

post_json() {
  local body=$1
  shift
  "$@" -H 'Content-Type: application/json' --data "$body"
}

assert_json() {
  local description=$1 response=$2
  shift 2
  jq -e "$@" >/dev/null <<<"$response" || fail "$description. Response: $response"
}

wait_json() {
  local deadline=$1 description=$2 predicate=$3
  shift 3
  local response=''

  # Return the matching response so callers can read the state that passed.
  while (( SECONDS < deadline )); do
    if response=$("$@" 2>/dev/null) && jq -e "$predicate" >/dev/null 2>&1 <<<"$response"; then
      printf '%s\n' "$response"
      return
    fi
    sleep 2
  done

  printf 'E2E failure: timed out waiting for %s. Last response: %s\n' \
    "$description" "${response:0:1500}" >&2
  return 1
}

# Test fixtures

register_customer() {
  local payload response

  customer="e2e-$run_id-$1@example.test"
  payload=$(jq -nc --arg email "$customer" '{email:$email,password:"compose-e2e-only"}')
  response=$(post_json "$payload" request "$base_url/auth/register")
  token=$(jq -er '.token | strings | select(length > 0)' <<<"$response") || fail 'registration returned no JWT'
}

place_order() {
  local quantity=$1 payload response

  payload=$(jq -nc --arg id "$product_id" --argjson price "$price" --argjson quantity "$quantity" \
    '{items:[{product_id:$id,quantity:$quantity,price:$price}],currency:"GBP"}')
  response=$(post_json "$payload" api "$base_url/api/orders")

  # The POST records a pending order. The asynchronous worker advances it later.
  assert_json 'order creation returned an unexpected response' "$response" \
    --argjson quantity "$quantity" --argjson price "$price" \
    '.status == "pending" and .total == ($quantity * $price) and (.id | type == "number" and . > 0 and floor == .)'
  order_id=$(jq -r '.id' <<<"$response")
}

# Stack readiness

printf 'Waiting for LocalStack and HTTP services\n'
deadline=$((SECONDS + readiness_timeout))

# Compose can report a container running before the SQS queues exist or the
# services have finished their database migrations. Share one startup deadline.
wait_json "$deadline" 'the LocalStack SQS initialization hook' \
  '.completed and any(.scripts[]?; .name == "init.sh" and .state == "SUCCESSFUL")' \
  request "$localstack_url/_localstack/init/ready" >/dev/null
wait_json "$deadline" 'the API gateway' '.status == "ok"' request "$base_url/healthz" >/dev/null

for service in orders inventory payments notifications shipping; do
  wait_json "$deadline" "$service readiness" '.status == "ok"' \
    request "$base_url/api/$service/healthz" >/dev/null
done

wait_json "$deadline" 'the dashboard' '.status == "ok"' \
  request "$dashboard_url/dashboard/healthz" >/dev/null

# Gateway authorization and initial inventory

status=$(curl --silent --show-error --connect-timeout 3 --max-time 8 --output /dev/null \
  --write-out '%{http_code}' "$base_url/api/orders")
[[ "$status" == 401 ]] || fail "an order request without a JWT returned HTTP $status, expected 401"

register_customer 1
product_payload=$(jq -nc --arg id "$product_id" --argjson price "$price" \
  '{id:$id,sku:$id,name:"E2E test product",price:$price,stock:2}')
product=$(post_json "$product_payload" api "$base_url/api/inventory/products")
assert_json 'product creation failed' "$product" --arg id "$product_id" '.id == $id and .status == "created"'

# Fulfillment from order creation through SQS

printf 'Testing order fulfillment through LocalStack SQS\n'
order_status=''

for attempt in {1..6}; do
  if (( attempt > 1 )); then
    register_customer "$attempt"
  fi
  place_order 1

  order=$(wait_json "$((SECONDS + order_timeout))" "order $order_id to process" \
    '.status == "processing" or .status == "cancelled"' api "$base_url/api/orders/$order_id")
  order_status=$(jq -r '.status' <<<"$order")
  if [[ "$order_status" == processing ]]; then
    break
  fi

  # A cancellation can also mean a broken workflow. Retry only when this
  # customer has a decline notification and the worker has released the stock.
  history=$(api "$base_url/api/notifications/history?recipient=$customer")
  assert_json "order $order_id was cancelled without a recorded payment decline" "$history" \
    'any(.[]; .template == "payment_failed" and .status == "sent")'
  wait_json "$((SECONDS + order_timeout))" "stock release after order $order_id was declined" \
    '.stock == 2 and .reserved == 0 and .available == 2' \
    api "$base_url/api/inventory/products/$product_id" >/dev/null
  printf 'Order %s received a simulated payment decline (attempt %s of 6)\n' "$order_id" "$attempt"
done

[[ "$order_status" == processing ]] || fail 'all six payment attempts were declined'

balance=$(api "$base_url/api/payments/balance/$customer")
assert_json 'the fulfilled order was not charged exactly once' "$balance" \
  --argjson price "$price" '.total_charged == $price and .total_refunded == 0'

stock=$(api "$base_url/api/inventory/products/$product_id")
assert_json 'the reservation did not consume one unit of stock' "$stock" \
  '.stock == 1 and .reserved == 0 and .available == 1'

shipments=$(api "$base_url/api/shipping/shipments")
tracking=$(jq -er --argjson id "$order_id" \
  '.[] | select(.order_id == $id) | .tracking_number | strings | select(length > 0)' <<<"$shipments") ||
  fail "no tracking number for order $order_id"
[[ -n "$tracking" && "$tracking" != *$'\n'* ]] || fail "expected one tracking number for order $order_id"

# Carrier callbacks and customer-visible results

# The shipping service publishes the carrier status to SQS. Wait for the worker
# to apply each status to the order before sending the next update.
for status in shipped delivered; do
  payload=$(jq -nc --arg tracking "$tracking" --arg status "$status" \
    '{tracking_number:$tracking,status:$status,description:"Compose E2E carrier update"}')
  webhook=$(post_json "$payload" request "$base_url/api/shipping/webhook")
  assert_json "carrier update $status was not accepted" "$webhook" '.status == "accepted"'

  wait_json "$((SECONDS + order_timeout))" "order $order_id to become $status" \
    ".status == \"$status\"" api "$base_url/api/orders/$order_id" >/dev/null
done

# Delivery status can become visible before the notification is recorded.
wait_json "$((SECONDS + order_timeout))" "confirmation, shipment, and delivery notifications for order $order_id" \
  '[.[] | select(.status == "sent") | .template] | contains(["order_confirmed","order_shipped","order_delivered"])' \
  api "$base_url/api/notifications/history?recipient=$customer" >/dev/null

summary=$(request "$dashboard_url/dashboard/summary")
assert_json 'the dashboard did not report the delivered order and revenue' "$summary" \
  --argjson price "$price" '.orders.by_status.delivered >= 1 and .revenue.total >= $price'

# Cancellation before payment when inventory is insufficient

printf 'Testing cancellation when stock is insufficient\n'
register_customer out-of-stock

# The first order leaves one unit in stock. Ordering two should cancel this order.
place_order 2
wait_json "$((SECONDS + order_timeout))" "order $order_id to be cancelled" \
  '.status == "cancelled"' api "$base_url/api/orders/$order_id" >/dev/null

balance=$(api "$base_url/api/payments/balance/$customer")
assert_json 'the out-of-stock order charged the customer' "$balance" '.total_charged == 0'
history=$(api "$base_url/api/notifications/history?recipient=$customer")
assert_json 'the out-of-stock order reached payment processing' "$history" \
  'all(.[]; .template != "payment_failed")'

stock=$(api "$base_url/api/inventory/products/$product_id")
assert_json 'the out-of-stock order altered stock' "$stock" '.stock == 1 and .reserved == 0 and .available == 1'

printf 'End-to-end tests passed\n'
