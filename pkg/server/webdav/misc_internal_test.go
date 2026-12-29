package webdav

import (
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/library"
)

func TestConvertToXMLUsesHTTPDate(t *testing.T) {
	t.Parallel()
	got := string(convertToXML("/", &library.FileInfo{}, nil))
	const want = "<d:getlastmodified>Mon, 01 Jan 0001 00:00:00 GMT</d:getlastmodified>"
	if !strings.Contains(got, want) {
		t.Fatalf("PROPFIND body = %s, want it to contain %s", got, want)
	}
}
