package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/sirrobot01/decypharr/internal/core/provider"
)

type HTTPDownloader struct {
	client provider.Doer
}

func NewHTTPDownloader(client provider.Doer) HTTPDownloader { return HTTPDownloader{client: client} }

func (d HTTPDownloader) Download(ctx context.Context, request DownloadRequest, into io.Writer) error {
	asked, err := http.NewRequestWithContext(ctx, http.MethodGet, request.Link, http.NoBody)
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
