package api

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
)

const maxFormParts = 1000

type Limits struct {
	Body int64
	File int64
}

type Upload struct {
	Field    string
	Filename string
	Content  []byte
}

type Form struct {
	Values  url.Values
	Uploads []Upload
}

type FormError struct {
	Status int
	Reason string
}

func (e *FormError) Error() string { return e.Reason }

func (f Form) Value(key string) string { return f.Values.Get(key) }

func (f Form) Files(field string) []Upload {
	var out []Upload
	for _, upload := range f.Uploads {
		if upload.Field == field {
			out = append(out, upload)
		}
	}
	return out
}

func ReadForm(w http.ResponseWriter, r *http.Request, limits Limits) (Form, *FormError) {
	r.Body = http.MaxBytesReader(w, r.Body, limits.Body)
	if IsMultipart(r) {
		return readMultipart(r, limits)
	}
	if err := r.ParseForm(); err != nil {
		return Form{}, formError(err, limits)
	}
	return Form{Values: r.Form}, nil
}

func IsMultipart(r *http.Request) bool {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && contentType == "multipart/form-data"
}

func readMultipart(r *http.Request, limits Limits) (Form, *FormError) {
	form := Form{Values: r.URL.Query()}
	reader, err := r.MultipartReader()
	if err != nil {
		return Form{}, formError(err, limits)
	}
	for range maxFormParts {
		part, nextErr := reader.NextPart()
		if errors.Is(nextErr, io.EOF) {
			return form, nil
		}
		if nextErr != nil {
			return Form{}, formError(nextErr, limits)
		}
		if failure := collect(&form, part, limits); failure != nil {
			return Form{}, failure
		}
	}
	return Form{}, &FormError{Status: http.StatusBadRequest, Reason: "the form has too many parts"}
}

func collect(f *Form, part *multipart.Part, limits Limits) *FormError {
	content, err := io.ReadAll(io.LimitReader(part, limits.File+1))
	switch {
	case err != nil:
		return formError(err, limits)
	case int64(len(content)) > limits.File:
		reason := fmt.Sprintf("a part of the form exceeds %d bytes", limits.File)
		return &FormError{Status: http.StatusRequestEntityTooLarge, Reason: reason}
	case part.FileName() != "":
		f.Uploads = append(f.Uploads, Upload{Field: part.FormName(), Filename: part.FileName(), Content: content})
	case part.FormName() != "":
		f.Values.Add(part.FormName(), string(content))
	}
	return nil
}

func formError(err error, limits Limits) *FormError {
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		reason := fmt.Sprintf("the request body exceeds %d bytes", limits.Body)
		return &FormError{Status: http.StatusRequestEntityTooLarge, Reason: reason}
	}
	return &FormError{Status: http.StatusBadRequest, Reason: "the form could not be read"}
}
