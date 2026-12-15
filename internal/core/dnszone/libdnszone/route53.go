package libdnszone

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/smithy-go"
	"github.com/libdns/route53"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// route53Region signs every Route 53 request: the service is global and
// lives in us-east-1. The region is fixed so the module never reads AWS_REGION.
const route53Region = "us-east-1"

// route53MaxAttempts bounds the AWS SDK's own retries of one request; the
// operation context bounds the total time.
const route53MaxAttempts = 3

// hostedZoneIDPattern is the shape of a Route 53 hosted zone ID.
var hostedZoneIDPattern = regexp.MustCompile(`^[A-Z0-9]{1,32}$`)

// Route53 is the Amazon Route 53 provider. The customer creates an IAM user
// whose policy allows route53:ListResourceRecordSets and
// route53:ChangeResourceRecordSets on the one hosted zone, and gives
// Concord that user's access key and the hosted zone ID. With the zone ID
// the module never lists hosted zones, so route53:ListHostedZonesByName
// (which cannot be limited to one zone) is not needed either.
//
// The module falls back to the AWS default credential chain (environment
// variables, shared config, instance metadata) when the key pair is empty,
// and ends the process with log.Fatalf when the SDK configuration cannot be
// loaded. Both are closed here: the registry refuses an empty key, and New
// loads the same configuration first, so a broken environment is an error of
// that one connection instead of a dead core.
func Route53() Factory {
	return Factory{
		Info: ports.DNSProviderInfo{
			Name: "route53", Title: "Amazon Route 53",
			Fields: []ports.DNSCredentialField{
				{
					Name: "access_key_id", Required: true,
					Description: "The access key ID of an IAM user that may list and change the record sets of this hosted zone only.",
				},
				{
					Name: "secret_access_key", Required: true,
					Description: "The secret access key of that IAM user.",
				},
				{
					Name:        "hosted_zone_id",
					Description: "The ID of the hosted zone (for example Z0123456789ABC). Recommended: without it the IAM user also needs route53:ListHostedZonesByName on all hosted zones.",
				},
			},
		},
		New:      newRoute53Provider,
		Classify: classifyRoute53,
	}
}

func newRoute53Provider(fields map[string]string, _ *http.Client) (Provider, error) {
	if fields["access_key_id"] == "" || fields["secret_access_key"] == "" {
		return nil, errors.New("route53: access_key_id and secret_access_key are required")
	}
	if id := fields["hosted_zone_id"]; id != "" && !hostedZoneIDPattern.MatchString(id) {
		return nil, errors.New("route53: hosted_zone_id is not a hosted zone ID")
	}
	static := credentials.NewStaticCredentialsProvider(fields["access_key_id"], fields["secret_access_key"], "")
	if _, err := awsconfig.LoadDefaultConfig(context.Background(),
		awsconfig.WithRegion(route53Region), awsconfig.WithCredentialsProvider(static)); err != nil {
		return nil, errors.New("route53: the AWS SDK configuration of the core cannot be loaded")
	}
	return &route53.Provider{
		Region: route53Region, AccessKeyId: fields["access_key_id"], SecretAccessKey: fields["secret_access_key"],
		HostedZoneID: fields["hosted_zone_id"], MaxRetries: route53MaxAttempts,
	}, nil
}

// classifyRoute53 maps AWS API error codes and, failing that, the HTTP status
// of the response to a code.
func classifyRoute53(err error) (model.DNSProviderErrorCode, bool) {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "AccessDenied", "AccessDeniedException", "InvalidClientTokenId", "InvalidAccessKeyId",
			"SignatureDoesNotMatch", "UnrecognizedClientException", "ExpiredToken", "AuthFailure":
			return model.DNSErrAuth, true
		case "NoSuchHostedZone":
			return model.DNSErrZoneNotFound, true
		case "Throttling", "ThrottlingException", "PriorRequestNotComplete", "TooManyRequestsException", "RequestLimitExceeded":
			return model.DNSErrRateLimited, true
		}
	}
	if strings.Contains(err.Error(), "HostedZoneNotFound") {
		return model.DNSErrZoneNotFound, true
	}
	var responseErr *awshttp.ResponseError
	if errors.As(err, &responseErr) {
		return ByStatus(responseErr.HTTPStatusCode(), false), true
	}
	if apiErr != nil {
		if apiErr.ErrorFault() == smithy.FaultServer {
			return model.DNSErrUnavailable, true
		}
		return model.DNSErrRejected, true
	}
	return "", false
}
