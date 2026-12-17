package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"cloud.google.com/go/auth/credentials"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
)

type CredentialSettings struct {
	Kind               string `json:"kind"`
	ServiceAccountPath string `json:"serviceAccountPath,omitempty"`
	Audience           string `json:"audience,omitempty"`
	Executable         string `json:"executable"`
}

// Secrets are read only in the helper and tokens travel on private stdout.
// No token, private key or service-account JSON is written to the Actor disk.
func RunCredentialHelper(input io.Reader, output io.Writer) error {
	var cfg CredentialSettings
	if json.NewDecoder(io.LimitReader(input, 65536)).Decode(&cfg) != nil {
		return fmt.Errorf("invalid credential request")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var token string
	var expiry time.Time
	switch cfg.Kind {
	case "gdch":
		if !filepath.IsAbs(cfg.ServiceAccountPath) || cfg.Audience == "" {
			return fmt.Errorf("GDCH requires an absolute service-account path and audience")
		}
		file, err := os.Open(cfg.ServiceAccountPath)
		if err != nil {
			return fmt.Errorf("GDCH credential file is unavailable")
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 4<<20))
		if err != nil || len(data) >= 4<<20 {
			return fmt.Errorf("invalid GDCH credential file")
		}
		client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone(), Timeout: 60 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
		cred, err := credentials.NewCredentialsFromJSON(credentials.GDCHServiceAccount, data, &credentials.DetectOptions{STSAudience: cfg.Audience, DisableAsyncRefresh: true, Client: client})
		if err != nil {
			return fmt.Errorf("GDCH credential configuration failed")
		}
		value, err := cred.Token(ctx)
		if err != nil {
			return fmt.Errorf("GDCH token exchange failed")
		}
		token, expiry = value.Value, value.Expiry
	case "azure-entra":
		credential, err := azidentity.NewDefaultAzureCredential(nil)
		if err != nil {
			return fmt.Errorf("Azure credential configuration failed")
		}
		value, err := credential.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{"https://cognitiveservices.azure.com/.default"}})
		if err != nil {
			return fmt.Errorf("Azure credential acquisition failed")
		}
		token, expiry = value.Token, value.ExpiresOn
	default:
		return fmt.Errorf("unsupported credential source")
	}
	if token == "" || len(token) > 65536 || !expiry.After(time.Now()) {
		return fmt.Errorf("credential provider returned an invalid token")
	}
	return json.NewEncoder(output).Encode(map[string]any{"accessToken": token, "expiresAt": expiry})
}
