package libdnszone_test

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/digitalocean/godo"
	libdnsazure "github.com/libdns/azure"
	libdnsroute53 "github.com/libdns/route53"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/dnszone/libdnszone"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

// Credentials that look like the real thing; the tests prove they never
// reach an error.
const (
	route53AccessKeyID     = "AKIAFAKEFAKEFAKE0001"
	route53SecretAccessKey = "route53-secret-access-key-0123456789"
	azureClientSecret      = "azure-client-secret-0123456789"
	azureTenantID          = "11111111-2222-3333-4444-555555555555"
)

var (
	route53Credentials = map[string]string{
		"access_key_id": route53AccessKeyID, "secret_access_key": route53SecretAccessKey, "hosted_zone_id": "Z0123456789ABC",
	}
	azureCredentials = map[string]string{
		"subscription_id": "00000000-0000-0000-0000-000000000000", "resource_group": "dns-rg",
		"tenant_id": azureTenantID, "client_id": "66666666-7777-8888-9999-000000000000", "client_secret": azureClientSecret,
	}
)

// openThroughFactory opens a client of the real factory's configuration
// (credential fields, unwritable types, TXT limit, classification) over a
// fake libdns provider, since the provider modules cannot reach a fake API.
func openThroughFactory(t *testing.T, factory libdnszone.Factory, p libdnszone.Provider, credentials map[string]string) ports.DNSZoneClient {
	t.Helper()
	factory.New = func(map[string]string, *http.Client) (libdnszone.Provider, error) { return p, nil }
	reg, err := libdnszone.New(libdnszone.Options{}, factory)
	require.NoError(t, err)
	c, err := reg.Open(factory.Info.Name, credentials)
	require.NoError(t, err)
	return c
}

func TestContractOverTheMoreProvidersConfiguration(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		factory     libdnszone.Factory
		credentials map[string]string
		limits      porttest.DNSZoneLimits
	}{
		"route53": {libdnszone.Route53(), route53Credentials, porttest.DNSZoneLimits{}},
		"azure":   {libdnszone.Azure(), azureCredentials, porttest.DNSZoneLimits{MaxTXTValueLength: 255}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			porttest.RunDNSZoneClientSuiteWithLimits(t, func(t *testing.T) (ports.DNSZoneClient, string) {
				t.Helper()
				return openThroughFactory(t, tc.factory, newFakeProvider(), tc.credentials), fmt.Sprintf("%szone%d.example", name, seq.Add(1))
			}, tc.limits)
		})
	}
}

func TestMoreProvidersAreListedWithTheirCredentialFields(t *testing.T) {
	t.Parallel()
	reg, err := libdnszone.New(libdnszone.Options{}, libdnszone.Route53(), libdnszone.DigitalOcean(), libdnszone.Azure())
	require.NoError(t, err)
	required := map[string][]string{}
	optional := map[string][]string{}
	for _, info := range reg.Providers() {
		for _, field := range info.Fields {
			assert.NotEmpty(t, field.Description, "%s.%s tells the customer which permission it needs", info.Name, field.Name)
			if field.Required {
				required[info.Name] = append(required[info.Name], field.Name)
			} else {
				optional[info.Name] = append(optional[info.Name], field.Name)
			}
		}
	}
	assert.Equal(t, map[string][]string{
		"route53":      {"access_key_id", "secret_access_key"},
		"digitalocean": {"api_token"},
		"azure":        {"subscription_id", "resource_group", "tenant_id", "client_id", "client_secret"},
	}, required)
	assert.Equal(t, map[string][]string{"route53": {"hosted_zone_id"}}, optional)
}

func TestRoute53BuildsAProviderThatNeverUsesAmbientCredentials(t *testing.T) {
	t.Parallel()
	p, err := libdnszone.Route53().New(route53Credentials, nil)
	require.NoError(t, err)
	provider, ok := p.(*libdnsroute53.Provider)
	require.True(t, ok)
	assert.Equal(t, route53AccessKeyID, provider.AccessKeyId)
	assert.Equal(t, route53SecretAccessKey, provider.SecretAccessKey)
	assert.Equal(t, "Z0123456789ABC", provider.HostedZoneID)
	assert.Equal(t, "us-east-1", provider.Region, "the region is fixed, never read from AWS_REGION")
	assert.Empty(t, provider.Profile)
	assert.Empty(t, provider.SessionToken)
}

func TestRoute53RefusesIncompleteOrMalformedCredentials(t *testing.T) {
	t.Parallel()
	cases := map[string]map[string]string{
		"no access key":      {"secret_access_key": route53SecretAccessKey},
		"no secret key":      {"access_key_id": route53AccessKeyID},
		"zone id with slash": {"access_key_id": route53AccessKeyID, "secret_access_key": route53SecretAccessKey, "hosted_zone_id": "/hostedzone/Z1"},
		"lower case zone id": {"access_key_id": route53AccessKeyID, "secret_access_key": route53SecretAccessKey, "hosted_zone_id": "z1"},
	}
	for name, credentials := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := libdnszone.Route53().New(credentials, nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), route53SecretAccessKey)
		})
	}
}

// TestRoute53BrokenSDKConfigurationIsAnErrorNotAProcessExit proves the
// pre-check of New: libdns/route53 would call log.Fatalf for it. Not
// parallel: it sets an environment variable.
func TestRoute53BrokenSDKConfigurationIsAnErrorNotAProcessExit(t *testing.T) {
	t.Setenv("AWS_PROFILE", "profile-that-does-not-exist")
	_, err := libdnszone.Route53().New(route53Credentials, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), route53SecretAccessKey)
}

func TestRoute53Classification(t *testing.T) {
	t.Parallel()
	classify := libdnszone.Route53().Classify
	awsStatus := func(status int) error {
		return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: errors.New("provider text"),
		}}
	}
	apiError := func(code string, fault smithy.ErrorFault) error {
		return fmt.Errorf("wrapped: %w", &smithy.GenericAPIError{Code: code, Message: "provider text", Fault: fault})
	}
	cases := map[string]struct {
		err  error
		want model.DNSProviderErrorCode
		ok   bool
	}{
		"access denied":            {apiError("AccessDenied", smithy.FaultClient), model.DNSErrAuth, true},
		"bad access key":           {apiError("InvalidClientTokenId", smithy.FaultClient), model.DNSErrAuth, true},
		"bad signature":            {apiError("SignatureDoesNotMatch", smithy.FaultClient), model.DNSErrAuth, true},
		"no such hosted zone":      {apiError("NoSuchHostedZone", smithy.FaultClient), model.DNSErrZoneNotFound, true},
		"zone not found by name":   {errors.New("HostedZoneNotFound: No zones found for the domain acme.com"), model.DNSErrZoneNotFound, true},
		"throttled":                {apiError("Throttling", smithy.FaultClient), model.DNSErrRateLimited, true},
		"prior request pending":    {apiError("PriorRequestNotComplete", smithy.FaultClient), model.DNSErrRateLimited, true},
		"invalid change batch":     {apiError("InvalidChangeBatch", smithy.FaultClient), model.DNSErrRejected, true},
		"server fault":             {apiError("ServiceUnavailable", smithy.FaultServer), model.DNSErrUnavailable, true},
		"unknown code, client":     {apiError("SomethingNew", smithy.FaultUnknown), model.DNSErrRejected, true},
		"http 503":                 {awsStatus(http.StatusServiceUnavailable), model.DNSErrUnavailable, true},
		"http 403":                 {awsStatus(http.StatusForbidden), model.DNSErrAuth, true},
		"transport error, no code": {errors.New("dial tcp: refused"), "", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := classify(tc.err)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAzureBuildsAClientSecretProvider(t *testing.T) {
	t.Parallel()
	p, err := libdnszone.Azure().New(azureCredentials, nil)
	require.NoError(t, err)
	provider, ok := p.(*libdnsazure.Provider)
	require.True(t, ok)
	assert.Equal(t, azureTenantID, provider.TenantId)
	assert.Equal(t, azureCredentials["client_id"], provider.ClientId)
	assert.Equal(t, azureClientSecret, provider.ClientSecret, "all three are set, so the module never falls back to a managed identity")
	assert.Equal(t, "dns-rg", provider.ResourceGroupName)
}

func TestAzureRefusesIncompleteOrMalformedCredentials(t *testing.T) {
	t.Parallel()
	for field := range azureCredentials {
		t.Run("without "+field, func(t *testing.T) {
			t.Parallel()
			credentials := map[string]string{}
			for k, v := range azureCredentials {
				if k != field {
					credentials[k] = v
				}
			}
			_, err := libdnszone.Azure().New(credentials, nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), azureClientSecret)
		})
	}
	t.Run("tenant that is not an ID", func(t *testing.T) {
		t.Parallel()
		credentials := map[string]string{}
		for k, v := range azureCredentials {
			credentials[k] = v
		}
		credentials["tenant_id"] = "not a tenant/../x"
		_, err := libdnszone.Azure().New(credentials, nil)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), azureClientSecret)
	})
}

func TestAzureClassification(t *testing.T) {
	t.Parallel()
	classify := libdnszone.Azure().Classify
	signIn := func(status int) error {
		return fmt.Errorf("wrapped: %w", &azidentity.AuthenticationFailedError{RawResponse: &http.Response{StatusCode: status}})
	}
	cases := map[string]struct {
		err  error
		want model.DNSProviderErrorCode
		ok   bool
	}{
		"wrong secret":             {signIn(http.StatusBadRequest), model.DNSErrAuth, true},
		"sign-in without response": {fmt.Errorf("wrapped: %w", &azidentity.AuthenticationFailedError{}), model.DNSErrAuth, true},
		"sign-in unavailable":      {signIn(http.StatusBadGateway), model.DNSErrUnavailable, true},
		"sign-in throttled":        {signIn(http.StatusTooManyRequests), model.DNSErrRateLimited, true},
		"forbidden":                {&azcore.ResponseError{StatusCode: http.StatusForbidden}, model.DNSErrAuth, true},
		"no such zone":             {&azcore.ResponseError{StatusCode: http.StatusNotFound}, model.DNSErrZoneNotFound, true},
		"throttled":                {&azcore.ResponseError{StatusCode: http.StatusTooManyRequests}, model.DNSErrRateLimited, true},
		"conflict":                 {&azcore.ResponseError{StatusCode: http.StatusConflict}, model.DNSErrRejected, true},
		"unrelated":                {errors.New("dial tcp: refused"), "", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := classify(tc.err)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDigitalOceanClassification(t *testing.T) {
	t.Parallel()
	classify := libdnszone.DigitalOcean().Classify
	apiError := func(status int) error {
		return fmt.Errorf("wrapped: %w", &godo.ErrorResponse{Response: &http.Response{StatusCode: status}, Message: "provider text"})
	}
	cases := map[string]struct {
		err  error
		want model.DNSProviderErrorCode
		ok   bool
	}{
		"unauthorized":  {apiError(http.StatusUnauthorized), model.DNSErrAuth, true},
		"not found":     {apiError(http.StatusNotFound), model.DNSErrZoneNotFound, true},
		"rate limited":  {apiError(http.StatusTooManyRequests), model.DNSErrRateLimited, true},
		"server error":  {apiError(http.StatusBadGateway), model.DNSErrUnavailable, true},
		"unprocessable": {apiError(http.StatusUnprocessableEntity), model.DNSErrRejected, true},
		"no response":   {&godo.ErrorResponse{}, "", false},
		"unrelated":     {errors.New("dial tcp: refused"), "", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := classify(tc.err)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDigitalOceanRefusesAnEmptyToken(t *testing.T) {
	t.Parallel()
	_, err := libdnszone.DigitalOcean().New(map[string]string{}, nil)
	require.Error(t, err)
}

// TestOnlyTheMoreProvidersDeclareTheirLimits keeps the declared limits of
// the drivers in one place: a provider module that cannot write a type
// safely must say so, not fail halfway through an apply.
func TestMoreProvidersDeclareTheirLimits(t *testing.T) {
	t.Parallel()
	assert.ElementsMatch(t, []model.DNSRecordType{model.DNSTypeMX, model.DNSTypeSRV}, libdnszone.DigitalOcean().UnwritableTypes)
	assert.Equal(t, 255, libdnszone.Azure().MaxTXTValueLength)
	assert.Empty(t, libdnszone.Route53().UnwritableTypes)
}

// TestNoDriverBuildsAProviderWithoutCredentials is the guard of a class: a
// provider module that falls back to ambient credentials (environment, shared
// config, the host's identity) when its own fields are empty must never see
// empty fields. Every driver, present and future, is opened without any.
func TestNoDriverBuildsAProviderWithoutCredentials(t *testing.T) {
	t.Parallel()
	factories := []libdnszone.Factory{
		libdnszone.Cloudflare(), libdnszone.Hetzner(), libdnszone.Route53(), libdnszone.DigitalOcean(), libdnszone.Azure(),
	}
	reg, err := libdnszone.New(libdnszone.Options{}, factories...)
	require.NoError(t, err)
	for _, factory := range factories {
		t.Run(factory.Info.Name, func(t *testing.T) {
			t.Parallel()
			_, err := reg.Open(factory.Info.Name, map[string]string{})
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
}
