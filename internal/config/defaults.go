package config

import "time"

const (
	DefaultNFSPort uint16 = 20490
	DefaultSMBPort uint16 = 1445
)

const (
	DefaultPort     = "8282"
	DefaultLogLevel = "info"

	DefaultRateLimit                = "250/minute"
	DefaultTorrentsRefreshInterval  = "10m"
	DefaultDownloadsRefreshInterval = "5m"
	DefaultAutoExpireLinksAfter     = "3d"

	DefaultRclonePort = "5572"

	DefaultDFSChunkSize     = "8MB"
	DefaultDFSReadAheadSize = "128MB"
	DefaultDFSCacheExpiry   = "24h"
	DefaultDFSDiskCacheSize = "500MB"

	DefaultAccountSyncInterval = "10m"
	DefaultAvailableSlots      = 100 // This is for providers that does not provide available slots info

	DefaultRetryDelay    = 500 * time.Millisecond
	DefaultRetryDelayMax = 30 * time.Second
)

func ProviderRateLimit(provider string) string {
	switch provider {
	case "torbox":
		return "300/minute"
	case "alldebrid":
		return "600/minute"
	default:
		return DefaultRateLimit
	}
}

func ProviderRefreshInterval(provider string) string {
	if provider == "torbox" {
		return "30m"
	}
	return DefaultTorrentsRefreshInterval
}
