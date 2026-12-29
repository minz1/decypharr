package request

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// DecodeJSON decodes one JSON value directly from a response body.
//
// The standard-library decoder owns decoded strings instead of leaving them
// backed by the response document. That ownership boundary matters for large
// Arr responses: a path retained by an index must not keep the entire JSON
// document live. An empty body returns [io.EOF] and leaves out untouched.
func DecodeJSON(resp *http.Response, out any) error {
	if resp == nil || resp.Body == nil || out == nil {
		return nil
	}
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(out); err != nil {
		return err
	}
	return requireJSONEOF(decoder)
}

// DecodeJSONArray streams a top-level JSON array and visits one decoded item
// at a time. Memory is therefore bounded by the largest item plus values the
// visitor deliberately retains, rather than by the size of the whole array.
func DecodeJSONArray[T any](resp *http.Response, visit func(T) error) error {
	if resp == nil || resp.Body == nil || visit == nil {
		return nil
	}

	decoder := json.NewDecoder(resp.Body)
	opening, err := decoder.Token()
	if err != nil {
		return err
	}
	if opening == nil {
		return errors.New("expected JSON array, got null")
	}
	if opening != json.Delim('[') {
		return fmt.Errorf("expected JSON array, got %v", opening)
	}

	for decoder.More() {
		var item T
		if decodeErr := decoder.Decode(&item); decodeErr != nil {
			return decodeErr
		}
		if visitErr := visit(item); visitErr != nil {
			return visitErr
		}
	}
	closing, err := decoder.Token()
	if err != nil {
		return err
	}
	if closing != json.Delim(']') {
		return fmt.Errorf("expected end of JSON array, got %v", closing)
	}
	return requireJSONEOF(decoder)
}

func requireJSONEOF(decoder *json.Decoder) error {
	var extra json.RawMessage
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("decode trailing JSON: %w", err)
	}
	return errors.New("response body contains more than one JSON value")
}

// DoJSON executes req and decodes a successful response into out. An empty body
// is an error unless the status is 204 No Content. It drains and closes the body
// before it returns. Callers inspect the status for provider errors. Use Do when
// the caller must read an error response body.
func (c *Client) DoJSON(req *http.Request, out any) (*http.Response, error) {
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	success := resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
	if out != nil && success && resp.StatusCode != http.StatusNoContent {
		if decodeErr := DecodeJSON(resp, out); decodeErr != nil {
			return resp, fmt.Errorf("decode response: %w", decodeErr)
		}
	}
	return resp, nil
}
