package watcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	statsPath     = "/pub/stats/ripencc/delegated-ripencc-extended-latest"
	transfersPath = "/pub/stats/ripencc/transfers/transfers_latest.json"
	autnumPath    = "/ripe/dbase/split/ripe.db.aut-num.gz"
	orgPath       = "/ripe/dbase/split/ripe.db.organisation.gz"
)

// Variables so that tests can replace them.
var (
	baseURL    = "https://ftp.ripe.net"
	httpClient = newClient()
	retryDelay = 5 * time.Second
	now        = time.Now

	// The largest source file was 33 MiB in December 2026.
	maxDownload int64 = 100 << 20
)

func newClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = time.Minute
	tr.MaxResponseHeaderBytes = 64 << 10
	tr.DisableCompression = true // store files exactly as sent
	return &http.Client{Transport: tr, Timeout: 10 * time.Minute, CheckRedirect: checkRedirect}
}

// checkRedirect keeps requests on the original host and protocol.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if first := via[0].URL; req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
		return fmt.Errorf("refusing redirect to %s://%s", req.URL.Scheme, req.URL.Host)
	}
	if len(via) > 3 {
		return errors.New("too many redirects")
	}
	return nil
}

type sourceFiles struct {
	stats, transfers, autnum, org string
}

// fetchAll refreshes the cached source files one after another.
func fetchAll(ctx context.Context, dataDir string) (sourceFiles, error) {
	cache := filepath.Join(dataDir, "cache")
	files := sourceFiles{
		stats:     filepath.Join(cache, "delegated"),
		transfers: filepath.Join(cache, "transfers.json"),
		autnum:    filepath.Join(cache, "aut-num.gz"),
		org:       filepath.Join(cache, "organisation.gz"),
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return files, err
	}
	for _, f := range []struct{ url, path string }{
		{baseURL + statsPath, files.stats},
		{baseURL + autnumPath, files.autnum},
		{baseURL + orgPath, files.org},
		{baseURL + transfersPath, files.transfers},
	} {
		if err := fetch(ctx, f.url, f.path); err != nil {
			return files, err
		}
	}
	return files, nil
}

// fetch downloads url to path unless the cached copy is current. It retries
// because the server occasionally refuses connections.
func fetch(ctx context.Context, url, path string) error {
	const attempts = 5
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryDelay << (i - 1)):
			}
		}
		if err = fetchOnce(ctx, url, path); err == nil {
			return nil
		}
	}
	return fmt.Errorf("fetch %s: %w", url, err)
}

// fetchOnce uses the modification time of the cached file, which is set from
// Last-Modified, to make the request conditional.
func fetchOnce(ctx context.Context, url, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "as16-watcher")
	if st, err := os.Stat(path); err == nil {
		req.Header.Set("If-Modified-Since", st.ModTime().UTC().Format(http.TimeFormat))
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && req.Header.Get("If-Modified-Since") != "" {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	if resp.ContentLength > maxDownload {
		return fmt.Errorf("file too large: %d bytes", resp.ContentLength)
	}

	tmp := path + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, http.MaxBytesReader(nil, resp.Body, maxDownload))
	if err == nil && n == 0 {
		err = errors.New("empty file")
	}
	err = errors.Join(err, out.Sync(), out.Close())
	// A modification time in the future would hide later updates.
	t, terr := http.ParseTime(resp.Header.Get("Last-Modified"))
	if err == nil && terr == nil && t.Before(now()) {
		err = os.Chtimes(tmp, t, t)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	log.Printf("downloaded %s (%d bytes)", url, n)
	return os.Rename(tmp, path)
}
