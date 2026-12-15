package libdnszone

import (
	"errors"
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/libdns/azure"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// azureMaxTXTLength is the longest TXT character-string Azure DNS accepts.
// libdns/azure writes a TXT value as one string, so a longer value (an RSA
// DKIM key) is refused before it is sent instead of rejected after a delete.
const azureMaxTXTLength = 255

// Azure is the Azure DNS provider (management.azure.com). The customer
// registers an application (service principal), gives it the "DNS Zone
// Contributor" role on the one DNS zone resource, and creates a client
// secret.
//
// libdns/azure uses a managed or workload identity of the host when no
// client secret is set; all five fields are required here, so the core's own
// identity is never used. New builds the client-secret credential itself
// first, which checks the tenant and client IDs without a network call.
// Azure public cloud only: the module takes no sovereign cloud endpoint.
func Azure() Factory {
	return Factory{
		Info: ports.DNSProviderInfo{
			Name: "azure", Title: "Azure DNS",
			Fields: []ports.DNSCredentialField{
				{Name: "subscription_id", Required: true, Description: "The ID of the subscription that holds the DNS zone."},
				{Name: "resource_group", Required: true, Description: "The name of the resource group of the DNS zone."},
				{Name: "tenant_id", Required: true, Description: "The directory (tenant) ID of the application."},
				{Name: "client_id", Required: true, Description: "The application (client) ID of a service principal with the DNS Zone Contributor role on this zone."},
				{Name: "client_secret", Required: true, Description: "A client secret of that application."},
			},
		},
		MaxTXTValueLength: azureMaxTXTLength,
		New:               newAzureProvider,
		Classify:          classifyAzure,
	}
}

func newAzureProvider(credentials map[string]string, _ *http.Client) (Provider, error) {
	for _, field := range []string{"subscription_id", "resource_group", "tenant_id", "client_id", "client_secret"} {
		if credentials[field] == "" {
			return nil, errors.New("azure: " + field + " is required")
		}
	}
	if _, err := azidentity.NewClientSecretCredential(credentials["tenant_id"], credentials["client_id"], credentials["client_secret"], nil); err != nil {
		return nil, errors.New("azure: the tenant or client ID is not valid")
	}
	return &azure.Provider{
		SubscriptionId: credentials["subscription_id"], ResourceGroupName: credentials["resource_group"],
		TenantId: credentials["tenant_id"], ClientId: credentials["client_id"], ClientSecret: credentials["client_secret"],
	}, nil
}

// classifyAzure classifies by the HTTP status of the management API, and a
// failed sign-in (the token endpoint answers 400 or 401 for a wrong secret)
// as an authentication failure.
func classifyAzure(err error) (model.DNSProviderErrorCode, bool) {
	var signInErr *azidentity.AuthenticationFailedError
	if errors.As(err, &signInErr) {
		if signInErr.RawResponse != nil && (signInErr.RawResponse.StatusCode >= 500 || signInErr.RawResponse.StatusCode == http.StatusTooManyRequests) {
			return ByStatus(signInErr.RawResponse.StatusCode, false), true
		}
		return model.DNSErrAuth, true
	}
	var apiErr *azcore.ResponseError
	if errors.As(err, &apiErr) {
		return ByStatus(apiErr.StatusCode, false), true
	}
	return "", false
}
