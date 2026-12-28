package common

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSSRFProtectionRejectsLiteralPrivateAndReservedIPs(t *testing.T) {
	protection := &SSRFProtection{
		AllowPrivateIp:   false,
		DomainFilterMode: false,
		IpFilterMode:     false,
	}

	tests := []string{
		"127.0.0.1",
		"10.0.0.1",
		"169.254.169.254",
		"fc00::1",
		"::ffff:127.0.0.1",
	}
	for _, host := range tests {
		t.Run(host, func(t *testing.T) {
			require.Error(t, protection.ValidateNetworkTarget(host, 80))
		})
	}
}

func TestSSRFProtectionAllowsPrivateIPWhenExplicitlyEnabled(t *testing.T) {
	protection := &SSRFProtection{
		AllowPrivateIp:   true,
		DomainFilterMode: false,
		IpFilterMode:     false,
	}

	require.NoError(t, protection.ValidateNetworkTarget("10.0.0.1", 80))
}

func TestSSRFProtectionRejectsResolvedPrivateIP(t *testing.T) {
	protection := &SSRFProtection{
		AllowPrivateIp:         false,
		DomainFilterMode:       false,
		IpFilterMode:           false,
		ApplyIPFilterForDomain: true,
	}

	require.NoError(t, protection.ValidateNetworkTarget("example.com", 80))
	require.Error(t, protection.ValidateResolvedIP("example.com", net.ParseIP("169.254.169.254")))
}

func TestNewSSRFProtectionFromFetchSettingParsesPortRanges(t *testing.T) {
	protection, err := NewSSRFProtectionFromFetchSetting(false, false, false, nil, nil, []string{"80", "8000-8001"}, true)
	require.NoError(t, err)

	require.NoError(t, protection.ValidateNetworkTarget("example.com", 8001))
	require.Error(t, protection.ValidateNetworkTarget("example.com", 9000))
}

func TestSSRFProtectionNormalizesTrailingDotsAndRejectsEmptyDomains(t *testing.T) {
	blacklist := &SSRFProtection{
		AllowPrivateIp:   false,
		DomainFilterMode: false,
		DomainList:       []string{"evil.com", "*.blocked.example", "dotted-rule.example."},
		IpFilterMode:     false,
	}
	for _, blocked := range []string{
		"evil.com",
		"evil.com.",
		"EVIL.COM...",
		"sub.blocked.example.",
		"blocked.example.",
		"dotted-rule.example",
		"dotted-rule.example.",
		".",
		"...",
		"   ",
	} {
		t.Run("blacklist_reject_"+blocked, func(t *testing.T) {
			require.Error(t, blacklist.ValidateNetworkTarget(blocked, 443))
		})
	}
	require.NoError(t, blacklist.ValidateNetworkTarget("good.example", 443))
	require.NoError(t, blacklist.ValidateNetworkTarget("good.example.", 443))

	whitelist := &SSRFProtection{
		AllowPrivateIp:   false,
		DomainFilterMode: true,
		DomainList:       []string{"allowed.example", "*.sub.example"},
		IpFilterMode:     false,
	}
	require.NoError(t, whitelist.ValidateNetworkTarget("allowed.example.", 443))
	require.NoError(t, whitelist.ValidateNetworkTarget("api.sub.example.", 443))
	require.Error(t, whitelist.ValidateNetworkTarget(".", 443))
	require.Error(t, whitelist.ValidateNetworkTarget("...", 443))
	require.Error(t, whitelist.ValidateNetworkTarget("other.example.", 443))
	require.False(t, isDomainListed(".", []string{"."}))
	require.False(t, isDomainListed("", []string{"*."}))
}

func TestSSRFProtectionRejectsTrailingDotAndZonedPrivateIPLiterals(t *testing.T) {
	protection := &SSRFProtection{
		AllowPrivateIp:         false,
		DomainFilterMode:       false,
		IpFilterMode:           false,
		ApplyIPFilterForDomain: false,
	}

	for _, host := range []string{
		"127.0.0.1.",
		"169.254.169.254.",
		"169.254.169.254...",
		"::ffff:127.0.0.1.",
		"[::ffff:127.0.0.1]",
		"fe80::1%eth0",
		"[fe80::1%eth0]",
		"::1%.",
		"::ffff:127.0.0.1%.",
		"::ffff:169.254.169.254%.",
	} {
		t.Run("target_"+host, func(t *testing.T) {
			require.Error(t, protection.ValidateNetworkTarget(host, 80))
		})
	}

	for _, rawURL := range []string{
		"http://127.0.0.1./latest/meta-data/",
		"http://169.254.169.254./latest/meta-data/",
		"http://[::ffff:127.0.0.1]/admin",
		"http://[fe80::1%25eth0]/admin",
		"http://[::1%25.]/admin",
		"http://[::ffff:169.254.169.254%25.]/latest/meta-data/",
	} {
		t.Run("url_"+rawURL, func(t *testing.T) {
			require.Error(t, protection.ValidateURL(rawURL))
		})
	}
}
