package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

type HTTPDownloader struct {
	client *http.Client
}

func NewHTTPDownloader(options ...DownloadOption) HTTPDownloader {
	return HTTPDownloader{client: publicClient(options)}
}

func (d HTTPDownloader) Download(ctx context.Context, request DownloadRequest, into io.Writer) error {
	target, err := url.Parse(request.Link)
	if err != nil || target.Scheme != "http" && target.Scheme != "https" || target.Host == "" {
		return errors.New("the download link is not an http or https URL")
	}
	asked, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return errors.New("the download link is not a URL")
	}
	response, err := d.client.Do(asked)
	if err != nil {
		if failed, wrapped := errors.AsType[*url.Error](err); wrapped {
			err = failed.Err
		}
		return fmt.Errorf("fetch the file: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch the file: status %d", response.StatusCode)
	}
	if _, err = io.Copy(into, response.Body); err != nil {
		return fmt.Errorf("read the file: %w", err)
	}
	return nil
}
