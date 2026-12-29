package premiumize

import (
	"context"
	"encoding/json"
	"net/url"
	"path"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/provider"
)

const (
	listPath  = "/api/transfer/list"
	maxDepth  = 16
	percent   = 100
	folderRow = "folder"
)

type transfer struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Status   string  `json:"status"`
	Progress float64 `json:"progress"`
	FolderID looseID `json:"folder_id"`
	FileID   looseID `json:"file_id"`
}

type looseID string

func (id *looseID) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		*id = looseID(text)
		return nil
	}
	var numeric json.Number
	if err := json.Unmarshal(data, &numeric); err != nil {
		return err
	}
	*id = looseID(numeric)
	return nil
}

type item struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
	Size int64  `json:"size"`
	Link string `json:"link"`
}

type listing struct {
	transfers []transfer
	settled   bool
	reason    string
	fault     provider.Fault
}

func (c *Client) transfers(ctx context.Context) listing {
	reply, fault := c.Exchange(ctx, provider.Get(listPath, nil))
	switch {
	case fault.Failed():
		return listing{fault: fault}
	case reply.Unsettled():
		return listing{reason: "the listing was redirected"}
	case reply.NoContent():
		return listing{settled: true}
	}
	var body struct {
		Status    string     `json:"status"`
		Transfers []transfer `json:"transfers"`
	}
	unread := reply.Decode(&body)
	if fault = classify(reply); !fault.Failed() {
		fault = unread
	}
	switch {
	case fault.Failed():
		return listing{fault: fault}
	case body.Transfers == nil:
		return listing{reason: "no transfer list"}
	}
	seen := make(map[string]bool, len(body.Transfers))
	for _, row := range body.Transfers {
		if !provider.Named(row.ID) || seen[row.ID] {
			return listing{transfers: body.Transfers, reason: "an empty or repeated id"}
		}
		seen[row.ID] = true
	}
	return listing{transfers: body.Transfers, settled: true}
}

func (c *Client) List(ctx context.Context) provider.ListResult {
	got := c.transfers(ctx)
	if got.fault.Failed() {
		return provider.ListFailure(c.Scope(), got.fault)
	}
	out := provider.ListResult{Settled: got.settled, Reason: got.reason}
	for _, row := range got.transfers {
		if provider.Named(row.ID) {
			out.Torrents = append(out.Torrents, provider.ListedTorrent{
				ProviderTorrentID: row.ID, Name: provider.SafeName(row.Name, row.ID),
			})
		}
	}
	return out
}

func (c *Client) read(ctx context.Context, id string) (provider.Reading, provider.Fault) {
	got := c.transfers(ctx)
	if got.fault.Failed() {
		return provider.Reading{}, got.fault
	}
	if !got.settled {
		return provider.Reading{}, provider.Fault{
			Kind: provider.FaultMissing, Reason: "Premiumize listing was unsettled",
		}
	}
	for _, row := range got.transfers {
		if row.ID != id {
			continue
		}
		out := provider.Reading{Progress: progress(row.Progress)}
		out.State, out.Reason = state(row.Status)
		if out.State != provider.StateDownloaded {
			return out, provider.Fault{}
		}
		var fault provider.Fault
		out.Files, fault = c.transferFiles(ctx, row)
		return out, fault
	}
	return provider.Reading{}, provider.Fault{Kind: provider.FaultMissing, Reason: "Premiumize lists no such transfer"}
}

func progress(reported float64) float64 {
	if reported > 1 {
		return provider.Fraction(reported, percent)
	}
	return provider.Fraction(reported, 1)
}

func state(status string) (provider.ReadingState, string) {
	switch strings.ToLower(status) {
	case "queued", "waiting":
		return provider.StateQueued, ""
	case "finished", "seeding":
		return provider.StateDownloaded, ""
	case "running":
		return provider.StateDownloading, ""
	case "error", "banned", "timeout":
		return provider.StateRejected, "Premiumize reports the transfer as " + status
	case "deleted":
		return provider.StateGone, "Premiumize reports the transfer as deleted"
	}
	return provider.StateOther, ""
}

func (c *Client) item(ctx context.Context, id string) (item, provider.Fault) {
	reply, fault := c.Exchange(ctx, provider.Get("/api/item/details", url.Values{"id": {id}}))
	if fault.Failed() {
		return item{}, fault
	}
	var found item
	refused := reply.Fault()
	if !refused.Failed() && !reply.Decode(&found).Failed() && found.ID == id {
		return found, provider.Fault{}
	}
	if fault = classify(reply); !fault.Failed() {
		fault = provider.TransientFault("Premiumize described no such item")
	}
	return item{}, fault
}

func (c *Client) transferFiles(ctx context.Context, row transfer) ([]provider.File, provider.Fault) {
	var files []provider.File
	var fault provider.Fault
	switch {
	case row.FileID != "":
		var single item
		if single, fault = c.item(ctx, string(row.FileID)); !fault.Failed() {
			files = append(files, file(single, single.Name))
		}
	case row.FolderID != "":
		files, fault = c.folder(ctx, string(row.FolderID), "", 0)
	}
	provider.AssignNames(files)
	return files, fault
}

func (c *Client) folder(ctx context.Context, id, prefix string, depth int) ([]provider.File, provider.Fault) {
	if depth > maxDepth {
		return nil, provider.TransientFault("the folder tree is too deep")
	}
	reply, fault := c.call(ctx, provider.Get("/api/folder/list", url.Values{"id": {id}}))
	if fault.Failed() {
		return nil, fault
	}
	var body struct {
		Content []item `json:"content"`
	}
	if fault = reply.Decode(&body); fault.Failed() {
		return nil, fault
	}
	var files []provider.File
	for _, entry := range body.Content {
		full := path.Join(prefix, entry.Name)
		if entry.Type != folderRow {
			files = append(files, file(entry, full))
			continue
		}
		nested, nestedFault := c.folder(ctx, entry.ID, full, depth+1)
		if nestedFault.Failed() {
			return nil, nestedFault
		}
		files = append(files, nested...)
	}
	return files, provider.Fault{}
}

func file(entry item, fullPath string) provider.File {
	link := entry.Link
	if link != "" && entry.ID != "" {
		link = linkScheme + entry.ID
	}
	return provider.NewFile(entry.ID, fullPath, entry.Size, link)
}
