package app

import (
	"encoding/json"

	"light-media/internal/download"
)

type cachedDownloaderClient struct {
	fingerprint string
	client      *download.Client
}

func downloaderConfigFingerprint(c download.Config) string {
	raw, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return tokenHash(string(raw))
}

// downloadClient reuses the HTTP session for one downloader. A new client has
// an empty cookie jar, so polling would otherwise log in again on every call.
// Settings invalidation and the config fingerprint both prevent stale use.
func (a *App) downloadClient(d DownloaderConfig) (*download.Client, error) {
	fingerprint := downloaderConfigFingerprint(d.Config)
	if fingerprint != "" {
		if cached, ok := a.downloaderClients.Load(d.ID); ok {
			entry := cached.(*cachedDownloaderClient)
			if entry.fingerprint == fingerprint {
				return entry.client, nil
			}
		}
	}
	client, err := download.New(d.Config)
	if err != nil {
		return nil, err
	}
	if fingerprint != "" {
		a.downloaderClients.Store(d.ID, &cachedDownloaderClient{fingerprint: fingerprint, client: client})
	}
	return client, nil
}
