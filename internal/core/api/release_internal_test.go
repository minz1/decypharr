package api

import (
	"testing"
)

func TestNZBNameSplitsThePasswordOff(t *testing.T) {
	t.Parallel()
	for filename, want := range map[string][2]string{
		"Show.nzb":          {"Show", ""},
		`C:\dir\Show.NZB`:   {"Show", ""},
		"Show {{p w&}}.nzb": {"Show", "p w&"},
		"{{only}}.nzb":      {"{{only}}", ""},
		"Show {{open.nzb":   {"Show {{open", ""},
		"Show.S01.mkv":      {"Show.S01.mkv", ""},
	} {
		if name, password := nzbName(filename); name != want[0] || password != want[1] {
			t.Errorf("%q: %q %q", filename, name, password)
		}
	}
}

func TestNZBSizeRefusesWhatIsPlainlyNoNZB(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"empty": "", "html": "<html></html>", "text": "not xml <", "no segments": "<nzb></nzb>",
	} {
		if _, err := nzbSize([]byte(content)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	latin := "<?xml version=\"1.0\" encoding=\"iso-8859-1\"?><nzb><file subject=\"caf\xe9\">" +
		`<segments><segment bytes="3">a</segment><segment bytes="-9">b</segment></segments></file></nzb>`
	if size, err := nzbSize([]byte(latin)); err != nil || size != 3 {
		t.Errorf("latin-1: %d, %v", size, err)
	}
	cut := `<nzb><file><segments><segment bytes="5">a</segment><broken`
	if size, err := nzbSize([]byte(cut)); err != nil || size != 5 {
		t.Errorf("a damaged tail is for the usenet parser to judge: %d, %v", size, err)
	}
}

func TestAnExplicitNZBPasswordWins(t *testing.T) {
	t.Parallel()
	content := []byte(`<nzb><file><segments><segment bytes="5">a</segment></segments></file></nzb>`)
	for explicit, want := range map[string]string{"": "named", "typed": "typed"} {
		request, err := AddRequest{Password: explicit}.WithNZB("Show {{named}}.nzb", content)
		if err != nil || request.Password != want || request.ReleaseName != "Show" || request.Size != 5 {
			t.Errorf("password %q: %+v, %v", explicit, request, err)
		}
	}
}

func TestATorrentUploadMayHoldAMagnet(t *testing.T) {
	t.Parallel()
	const hash = "3f2a9c0d8e7b6a5f4e3d2c1b0a9f8e7d6c5b4a39"
	content := []byte("magnet:?xt=urn:btih:" + hash + "&dn=Show&tr=udp%3A%2F%2Fa.example\nignored")
	request, err := AddRequest{Category: "sonarr"}.WithTorrentUpload("x.torrent", content, true)
	if err != nil {
		t.Fatal(err)
	}
	if request.InfoHash != hash || request.ReleaseName != "Show" || request.Category != "sonarr" {
		t.Errorf("request: %+v", request)
	}
	if request.Magnet != "magnet:?xt=urn:btih:"+hash+"&dn=Show" {
		t.Errorf("the trackers were kept: %s", request.Magnet)
	}
	if _, err = (AddRequest{}).WithTorrentUpload("x.torrent", []byte("junk"), false); err == nil {
		t.Error("junk was accepted")
	}
}
