package httpapi

import (
	"net/url"
	"strings"
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
)

func TestOIDCValidateEndpoint(t *testing.T) {
	issuer, err := url.Parse("https://idp.example.com/realms/qt")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	ok := "https://idp.example.com/realms/qt/protocol/openid-connect/token"
	if err := s.oidcValidateEndpoint(issuer, ok); err != nil {
		t.Fatalf("matching host: %v", err)
	}
	for _, ep := range []string{
		"http://idp.example.com/token",
		"https://evil.example.com/token",
		"https://user:pw@idp.example.com/token",
		"not-a-url",
	} {
		if err := s.oidcValidateEndpoint(issuer, ep); err == nil {
			t.Fatalf("endpoint %q should be rejected", ep)
		}
	}
}

func TestOIDCIssuerDiscoveryRequiresHTTPS(t *testing.T) {
	s := &Server{Cfg: &config.Config{}}
	s.Cfg.Flags.OIDC = true
	s.Cfg.OIDC.Issuer = "http://idp.example.com"
	s.Cfg.OIDC.ClientID = "qt"
	if _, err := s.oidcDiscover(t.Context()); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("http issuer must be rejected, got %v", err)
	}
}
