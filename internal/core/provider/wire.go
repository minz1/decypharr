package provider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
)

const (
	maxReplyBytes = 32 << 20
	formType      = "application/x-www-form-urlencoded"
	jsonType      = "application/json"
)

type Doer interface {
	Do(request *http.Request) (*http.Response, error)
}

type onceDoer interface {
	DoOnce(request *http.Request) (*http.Response, error)
}

type noRedirectDoer interface {
	DoNoRedirect(request *http.Request) (*http.Response, error)
}

type Call struct {
	Method      string
	Path        string
	Query       url.Values
	Body        []byte
	ContentType string
	Once        bool
}

type Reply struct {
	Status     int
	Header     http.Header
	Body       []byte
	Redirected bool
}

func Get(path string, query url.Values) Call {
	return Call{Method: http.MethodGet, Path: path, Query: query}
}

func PostForm(path string, form url.Values) Call {
	return Call{Method: http.MethodPost, Path: path, Body: []byte(form.Encode()), ContentType: formType, Once: true}
}

func PostJSON(path string, payload any) (Call, Fault) {
	body, err := json.Marshal(payload)
	if err != nil {
		return Call{}, TransientFault("encode request: " + err.Error())
	}
	return Call{Method: http.MethodPost, Path: path, Body: body, ContentType: jsonType, Once: true}, Fault{}
}

type Upload struct {
	Field    string
	Filename string
	Content  []byte
	Fields   map[string]string
}

func PostFile(path string, upload Upload) (Call, Fault) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(upload.Field, upload.Filename)
	if err == nil {
		_, err = part.Write(upload.Content)
	}
	for name, value := range upload.Fields {
		if err == nil {
			err = writer.WriteField(name, value)
		}
	}
	if err == nil {
		err = writer.Close()
	}
	if err != nil {
		return Call{}, TransientFault("encode upload: " + err.Error())
	}
	return Call{
		Method: http.MethodPost, Path: path, Body: body.Bytes(), ContentType: writer.FormDataContentType(), Once: true,
	}, Fault{}
}

func (r Reply) Fault() Fault {
	if r.Redirected {
		return TransientFault("the request was redirected")
	}
	if kind := ClassifyStatus(r.Status); kind != FaultNone {
		return Fault{Kind: kind, Reason: fmt.Sprintf("HTTP %d", r.Status)}
	}
	return Fault{}
}

func (r Reply) Explain(code FaultKind, reason string) Fault {
	fault := r.Fault()
	if !r.Protected() {
		fault.Kind = cmp.Or(code, FaultTransient)
	}
	if fault.Reason != "" {
		reason = fault.Reason + ": " + reason
	}
	fault.Reason = reason
	return fault
}

func (r Reply) Protected() bool {
	switch r.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusRequestTimeout,
		http.StatusTooManyRequests, http.StatusUnavailableForLegalReasons:
		return true
	}
	return r.Redirected || r.redirection() || r.Status >= http.StatusInternalServerError
}

func (r Reply) redirection() bool {
	return r.Status >= http.StatusMultipleChoices && r.Status < http.StatusBadRequest
}

func (r Reply) NoContent() bool { return !r.Redirected && r.Status == http.StatusNoContent }

func (r Reply) Unsettled() bool { return r.Redirected || r.redirection() }

func (r Reply) Decode(out any) Fault {
	if err := json.Unmarshal(r.Body, out); err != nil {
		return TransientFault("unreadable reply: " + err.Error())
	}
	return Fault{}
}

func (b *Base) Exchange(ctx context.Context, call Call) (Reply, Fault) {
	target := b.config.BaseURL + call.Path
	if len(call.Query) > 0 {
		target += "?" + call.Query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, call.Method, target, bytes.NewReader(call.Body))
	if err != nil {
		return Reply{}, b.transportFault(err)
	}
	if call.Once {
		request.GetBody = nil
	}
	request.Header.Set("Authorization", "Bearer "+b.config.APIKey)
	if b.config.UserAgent != "" {
		request.Header.Set("User-Agent", b.config.UserAgent)
	}
	if call.ContentType != "" {
		request.Header.Set("Content-Type", call.ContentType)
	}
	response, err := b.send(request, call.Once)
	if err != nil {
		return Reply{}, b.transportFault(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxReplyBytes+1))
	if err != nil {
		return Reply{}, b.transportFault(err)
	}
	if len(body) > maxReplyBytes {
		return Reply{}, TransientFault("the reply is too large")
	}
	return Reply{
		Status: response.StatusCode, Header: response.Header, Body: body,
		Redirected: response.Request != nil && response.Request.Response != nil,
	}, Fault{}
}

func (b *Base) send(request *http.Request, once bool) (*http.Response, error) {
	if single, ok := b.config.HTTP.(onceDoer); ok && once {
		return single.DoOnce(request)
	}
	if direct, ok := b.config.HTTP.(noRedirectDoer); ok {
		return direct.DoNoRedirect(request)
	}
	return b.config.HTTP.Do(request)
}

func (b *Base) transportFault(err error) Fault {
	if located, ok := errors.AsType[*url.Error](err); ok {
		err = located.Err
	}
	return TransientFault(strings.ReplaceAll(err.Error(), b.config.APIKey, "REDACTED"))
}
