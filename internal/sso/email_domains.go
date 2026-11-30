package sso

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

type emailDomainCache struct {
	mu      sync.Mutex
	until   time.Time
	domains []string
}

func emailDomainsIssuer(raw string) (*url.URL, error) {
	issuer, err := url.Parse(raw)
	if err != nil || issuer.Scheme != "https" || issuer.Host == "" || issuer.User != nil || issuer.RawQuery != "" || issuer.Fragment != "" {
		return nil, errors.New("invalid suite directory issuer")
	}
	return issuer, nil
}

// SupportsEmailRouting leaves legacy plaintext KyIdentity installs on manual sign-in.
func (p *Provider) SupportsEmailRouting() bool {
	if p.Kind != KindKyIdentity {
		return true
	}
	_, err := emailDomainsIssuer(p.flow.issuer)
	return err == nil
}

// EmailDomains returns the live provider's read-only domain list, or nil on failure.
func (p *Provider) EmailDomains(ctx context.Context) []string {
	if p.Kind != KindKyIdentity {
		return nil
	}
	cache := &p.emailDomains
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if time.Now().After(cache.until) {
		// A browser closing its tab must not decide the routing policy for other callers.
		cache.domains, _ = p.fetchEmailDomains(context.WithoutCancel(ctx))
		cache.until = time.Now().Add(time.Minute)
	}
	return cache.domains
}

func (p *Provider) fetchEmailDomains(ctx context.Context) ([]string, error) {
	dir, err := p.SuiteDirectory()
	if err != nil {
		return nil, err
	}
	issuer, err := emailDomainsIssuer(dir.Issuer)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer.JoinPath("api", "suite", "email-domains").String(), nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(dir.ClientID, dir.ClientSecret)
	req.Header.Set("Accept", "application/json")
	client := http.Client{}
	if dir.HTTP != nil {
		client = *dir.HTTP
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("suite email domains: HTTP %d", resp.StatusCode)
	}
	const maxBody = 16 << 10 // 50 DNS names, each at most 253 bytes.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	var result struct {
		Domains []string `json:"domains"`
	}
	if err != nil || len(body) > maxBody || json.Unmarshal(body, &result) != nil || result.Domains == nil || len(result.Domains) > 50 {
		return nil, errors.New("invalid suite email domains response")
	}
	return result.Domains, nil
}
