#!/usr/bin/env bash
# Removes what e2e/aws.sh made on a real AWS account: the queues, topics, and
# buckets whose names begin with the given prefix, in the region AWS_REGION.
#
#   e2e/aws-clean.sh tfbraid-trial-<run>-   what one run made
#   e2e/aws-clean.sh tfbraid-trial-         what every run made
#
# It refuses any other prefix, so that it can never remove what the test did
# not make. It can be run again: what is gone already is no error. It ends with
# an error if something with the prefix is left.
set -euo pipefail

prefix=${1:?usage: aws-clean.sh tfbraid-trial-<run>-}
case $prefix in
  tfbraid-trial-*) ;;
  *)
    echo "refusing the prefix $prefix: it must begin with tfbraid-trial-" >&2
    exit 2
    ;;
esac
[ -z "${AWS_ENDPOINT_URL:-}" ] || { echo "this is for real AWS; unset AWS_ENDPOINT_URL" >&2; exit 2; }
export AWS_REGION=${AWS_REGION:-ap-northeast-1} AWS_PAGER=
export AWS_DEFAULT_REGION=$AWS_REGION

# With nothing to list, the AWS CLI prints the word None for a text output.
queues() { aws sqs list-queues --queue-name-prefix "$prefix" --query 'QueueUrls[]' --output text | tr '\t' '\n' | grep -v '^None$' | grep . || true; }
topics() { aws sns list-topics --query 'Topics[].TopicArn' --output text | tr '\t' '\n' | grep ":$prefix" || true; }
buckets() { aws s3api list-buckets --query 'Buckets[].Name' --output text | tr '\t' '\n' | grep "^$prefix" || true; }

for url in $(queues); do
  echo "delete queue $url"
  aws sqs delete-queue --queue-url "$url" || true
done
for arn in $(topics); do
  echo "delete topic $arn"
  aws sns delete-topic --topic-arn "$arn" || true
done
for bucket in $(buckets); do
  echo "delete bucket $bucket"
  aws s3 rb "s3://$bucket" --force >/dev/null || true
done

# A deleted queue stays in the list for up to a minute.
for _ in $(seq 12); do
  left=$(queues; topics; buckets)
  [ -n "$left" ] || exit 0
  sleep 10
done
printf 'left over:\n%s\n' "$left" >&2
exit 1
