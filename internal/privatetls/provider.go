package privatetls

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/caddyserver/certmagic"
	"github.com/libdns/cloudflare"
	"github.com/libdns/libdns"
)

// ChallengeDNSProvider is the narrow DNS-01 surface permitted by Mesh:
// only append and delete of _acme-challenge TXT records, never SetRecords or
// mutations of A/AAAA/CNAME/service records.
type ChallengeDNSProvider interface {
	libdns.RecordAppender
	libdns.RecordDeleter
}

// challengeOnlyProvider routes DNS-01 TXT mutations to per-zone providers and
// rejects any non-challenge or non-TXT record at the boundary.
type challengeOnlyProvider struct {
	zones map[string]ChallengeDNSProvider
}

func newCloudflareChallengeProvider(zones []ZoneConfig) (*challengeOnlyProvider, error) {
	providers := make(map[string]ChallengeDNSProvider, len(zones))
	for _, zone := range zones {
		token, err := ReadTokenFile(zone.TokenFile)
		if err != nil {
			return nil, err
		}
		providers[zone.Domain] = &cloudflare.Provider{APIToken: token}
	}
	return newChallengeOnlyProvider(providers)
}

func newChallengeOnlyProvider(zones map[string]ChallengeDNSProvider) (*challengeOnlyProvider, error) {
	if len(zones) == 0 {
		return nil, errors.New("privatetls: at least one DNS-01 zone provider is required")
	}
	normalized := make(map[string]ChallengeDNSProvider, len(zones))
	for domain, provider := range zones {
		clean := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
		if err := validateCanonicalZone(clean); err != nil {
			return nil, err
		}
		if provider == nil {
			return nil, fmt.Errorf("privatetls: nil DNS provider for zone %s", clean)
		}
		normalized[clean] = provider
	}
	return &challengeOnlyProvider{zones: normalized}, nil
}

// Compile-time check that challengeOnlyProvider satisfies certmagic.DNSProvider.
var _ certmagic.DNSProvider = (*challengeOnlyProvider)(nil)

func (p *challengeOnlyProvider) AppendRecords(ctx context.Context, zone string, records []libdns.Record) ([]libdns.Record, error) {
	targetZone, provider, err := p.resolveZone(zone)
	if err != nil {
		return nil, err
	}
	if err := validateChallengeRecords(records); err != nil {
		return nil, err
	}
	created, err := provider.AppendRecords(ctx, targetZone, records)
	if err != nil {
		return nil, fmt.Errorf("privatetls: append challenge TXT in %s: %w", targetZone, err)
	}
	return created, nil
}

func (p *challengeOnlyProvider) DeleteRecords(ctx context.Context, zone string, records []libdns.Record) ([]libdns.Record, error) {
	targetZone, provider, err := p.resolveZone(zone)
	if err != nil {
		return nil, err
	}
	if err := validateChallengeRecords(records); err != nil {
		return nil, err
	}
	deleted, err := provider.DeleteRecords(ctx, targetZone, records)
	if err != nil {
		return nil, fmt.Errorf("privatetls: delete challenge TXT in %s: %w", targetZone, err)
	}
	return deleted, nil
}

func (p *challengeOnlyProvider) resolveZone(zone string) (string, ChallengeDNSProvider, error) {
	clean := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(zone)), ".")
	bestDomain := ""
	var bestProvider ChallengeDNSProvider
	for domain, provider := range p.zones {
		if clean != domain && !strings.HasSuffix(clean, "."+domain) {
			continue
		}
		if len(domain) > len(bestDomain) {
			bestDomain = domain
			bestProvider = provider
		}
	}
	if bestProvider == nil {
		return "", nil, fmt.Errorf("privatetls: DNS zone %q is not configured", zone)
	}
	return bestDomain + ".", bestProvider, nil
}

func validateChallengeRecords(records []libdns.Record) error {
	if len(records) == 0 {
		return errors.New("privatetls: empty DNS challenge record list")
	}
	for _, record := range records {
		rr := record.RR()
		if !strings.EqualFold(rr.Type, "TXT") {
			return fmt.Errorf("privatetls: refused non-TXT DNS mutation (%s %s)", rr.Type, rr.Name)
		}
		name := strings.ToLower(strings.TrimSuffix(rr.Name, "."))
		if name != "_acme-challenge" && !strings.HasPrefix(name, "_acme-challenge.") {
			return fmt.Errorf("privatetls: refused non-challenge DNS mutation (%s)", rr.Name)
		}
	}
	return nil
}
