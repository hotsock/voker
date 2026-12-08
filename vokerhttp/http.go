// Package vokerhttp provides adapters that convert Lambda events into
// standard net/http requests. It wraps [voker.Start] so users can pass
// an http.Handler instead of a typed Lambda handler.
//
// Usage:
//
//	vokerhttp.Start(mux, &vokerhttp.FunctionURL{})
//	vokerhttp.Start(mux, &vokerhttp.APIGatewayV2{})
//	vokerhttp.Start(mux, &vokerhttp.APIGatewayV1{})
//	vokerhttp.Start(mux, &vokerhttp.ALB{})
package vokerhttp

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/hotsock/voker"
)

type eventContextKey struct{}

// Adapter converts between a Lambda event type and net/http.
// Implement this interface for each Lambda event source.
//
// Vokerhttp provides four built-in adapters:
//   - [FunctionURL] for Lambda Function URLs
//   - [APIGatewayV2] for API Gateway v2 HTTP APIs
//   - [APIGatewayV1] for API Gateway v1 REST APIs
//   - [ALB] for Application Load Balancer target groups
type Adapter[E, R any] interface {
	// Request converts a Lambda event into an *http.Request.
	Request(ctx context.Context, event E) (*http.Request, error)

	// Response converts the *http.Response produced by the http.Handler into
	// a Lambda response. The response body is a stream; implementations that
	// need the full body must read it and are responsible for closing it.
	Response(resp *http.Response) (R, error)
}

// StreamingAdapter converts a Lambda event into an HTTP request and HTTP
// response metadata into the streaming Lambda integration format.
// [FunctionURL] and [APIGatewayV1] implement StreamingAdapter. API Gateway v2
// HTTP APIs and ALB Lambda targets do not support response streaming.
type StreamingAdapter[E any] interface {
	Request(ctx context.Context, event E) (*http.Request, error)
	StreamingResponseMetadata(statusCode int, header http.Header) StreamingResponseMetadata
}

// Start starts the Lambda runtime loop with a standard http.Handler
// and an Adapter that handles event format conversion.
//
// The original Lambda event is stored on the request context and can be
// retrieved using [EventFromContext]:
//
//	func handler(w http.ResponseWriter, r *http.Request) {
//	    event, ok := vokerhttp.EventFromContext[vokerhttp.FunctionURLRequest](r.Context())
//	}
//
// Usage:
//
//	vokerhttp.Start(mux, &vokerhttp.FunctionURL{})
//	vokerhttp.Start(mux, &vokerhttp.APIGatewayV2{}, voker.WithLogger(logger))
func Start[E, R any](handler http.Handler, adapter Adapter[E, R], opts ...voker.Option) {
	voker.Start(eventHandler(handler, adapter), opts...)
}

// StartStreaming starts the Lambda runtime loop with a standard
// http.Handler and streams handler writes to Lambda as they occur. The
// ResponseWriter passed to the handler implements [http.Flusher].
//
// The AWS integration must also be configured for streaming: Function URLs
// require RESPONSE_STREAM invoke mode, while API Gateway v1 REST API Lambda
// proxy integrations require STREAM response transfer mode and the response
// streaming invocation URI.
//
// Usage:
//
//	vokerhttp.StartStreaming(mux, &vokerhttp.FunctionURL{})
//	vokerhttp.StartStreaming(mux, &vokerhttp.APIGatewayV1{})
func StartStreaming[E any](handler http.Handler, adapter StreamingAdapter[E], opts ...voker.Option) {
	voker.Start(streamingEventHandler(handler, adapter), opts...)
}

// eventHandler builds the typed Lambda handler that Start passes to
// [voker.Start]. It is kept separate from Start so the event-to-request
// conversion, context propagation, and response conversion can be exercised
// without running the blocking runtime loop.
func eventHandler[E, R any](handler http.Handler, adapter Adapter[E, R]) func(context.Context, E) (R, error) {
	return func(ctx context.Context, event E) (R, error) {
		req, err := buildAdapterRequest(ctx, event, adapter.Request)
		if err != nil {
			var zero R
			return zero, fmt.Errorf("failed to build http request: %w", err)
		}

		writer := newBufferedResponseWriter()
		handler.ServeHTTP(writer, req)

		response, err := adapter.Response(writer.result())
		if err != nil {
			var zero R
			return zero, fmt.Errorf("failed to build lambda response: %w", err)
		}

		return response, nil
	}
}

// buildAdapterRequest attaches the Lambda event to ctx before calling the
// adapter so well-behaved adapters that pass ctx to http.NewRequestWithContext
// avoid a redundant http.Request shallow copy via req.WithContext.
func buildAdapterRequest[E any](ctx context.Context, event E, build func(context.Context, E) (*http.Request, error)) (*http.Request, error) {
	reqCtx := context.WithValue(ctx, eventContextKey{}, event)
	req, err := build(reqCtx, event)
	if err != nil {
		return nil, err
	}
	if req.Context() != reqCtx {
		// The adapter built the request from some other context. Always
		// attach the current event so a stale event of the same type already
		// present in that context can't shadow it.
		req = req.WithContext(context.WithValue(req.Context(), eventContextKey{}, event))
	}
	return req, nil
}

// bufferedResponseWriter is a minimal http.ResponseWriter that buffers the
// handler's response in memory for conversion into a buffered Lambda
// response. It implements [http.Flusher] as a no-op so handlers that flush
// work unchanged in buffered mode.
type bufferedResponseWriter struct {
	header      http.Header
	body        strings.Builder
	statusCode  int
	wroteHeader bool
}

func newBufferedResponseWriter() *bufferedResponseWriter {
	return &bufferedResponseWriter{header: make(http.Header)}
}

func (w *bufferedResponseWriter) Header() http.Header { return w.header }

func (w *bufferedResponseWriter) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	if statusCode < 100 || statusCode > 999 {
		panic(fmt.Sprintf("invalid WriteHeader code %v", statusCode))
	}
	// A buffered Lambda response has one final status code and cannot carry
	// 1xx informational responses.
	if statusCode >= 100 && statusCode <= 199 {
		return
	}
	w.statusCode = statusCode
	w.wroteHeader = true
}

func (w *bufferedResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(p)
}

func (w *bufferedResponseWriter) WriteString(s string) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.WriteString(s)
}

func (w *bufferedResponseWriter) Flush() {}

// bufferedBody exposes a bufferedResponseWriter's accumulated body both as a
// standard io.ReadCloser and directly as a string, so responseBody can return
// text responses without re-allocating and copying the payload.
type bufferedBody struct {
	strings.Reader
	str string
}

func newBufferedBody(s string) *bufferedBody {
	b := &bufferedBody{str: s}
	b.Reset(s)
	return b
}

func (*bufferedBody) Close() error { return nil }

func (b *bufferedBody) unreadString() string {
	return b.str[int(b.Size())-b.Len():]
}

// result snapshots the handler's output as an *http.Response for an
// [Adapter.Response] call.
func (w *bufferedResponseWriter) result() *http.Response {
	statusCode := w.statusCode
	if !w.wroteHeader {
		statusCode = http.StatusOK
	}
	body := w.body.String()
	return &http.Response{
		StatusCode:    statusCode,
		Header:        w.header,
		Body:          newBufferedBody(body),
		ContentLength: int64(len(body)),
	}
}

func streamingEventHandler[E any](handler http.Handler, adapter StreamingAdapter[E]) func(context.Context, E) (io.Reader, error) {
	return func(ctx context.Context, event E) (io.Reader, error) {
		req, err := buildAdapterRequest(ctx, event, adapter.Request)
		if err != nil {
			return nil, fmt.Errorf("failed to build http request: %w", err)
		}

		reader, writer := io.Pipe()
		responseWriter := newStreamingResponseWriter(writer, adapter.StreamingResponseMetadata)
		handlerResult := make(chan error, 1)
		go func() {
			var responseErr error
			defer func() {
				if recovered := recover(); recovered != nil {
					responseErr = fmt.Errorf("http handler panicked: %v", recovered)
				}
				_ = writer.CloseWithError(responseErr)
				handlerResult <- responseErr
			}()

			handler.ServeHTTP(responseWriter, req)
			responseErr = responseWriter.finish()
		}()

		select {
		case responseErr := <-handlerResult:
			return nil, responseErr
		case <-responseWriter.ready:
			// A metadata marshal or destination error can commit and finish before
			// the reader is returned. Prefer that error when it is already known.
			select {
			case responseErr := <-handlerResult:
				if responseErr != nil {
					return nil, responseErr
				}
			default:
			}
			return streamingHTTPResponse{PipeReader: reader}, nil
		}
	}
}

// EventFromContext retrieves the original Lambda event from the request context.
// The type parameter must match the event type for the adapter in use:
//
//	event, ok := vokerhttp.EventFromContext[vokerhttp.FunctionURLRequest](r.Context())
//	event, ok := vokerhttp.EventFromContext[vokerhttp.APIGatewayV2Request](r.Context())
//	event, ok := vokerhttp.EventFromContext[vokerhttp.APIGatewayV1Request](r.Context())
//	event, ok := vokerhttp.EventFromContext[vokerhttp.ALBRequest](r.Context())
func EventFromContext[E any](ctx context.Context) (E, bool) {
	event, ok := ctx.Value(eventContextKey{}).(E)
	return event, ok
}

// eventBodyReader returns an io.Reader for an event body, decoding base64 when
// flagged and avoiding extra allocations for empty or plain text bodies.
func eventBodyReader(body string, isBase64Encoded bool) (io.Reader, error) {
	if body == "" {
		return http.NoBody, nil
	}
	if isBase64Encoded {
		decoded, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			return nil, fmt.Errorf("failed to decode base64 body: %w", err)
		}
		return bytes.NewReader(decoded), nil
	}
	return strings.NewReader(body), nil
}

// responseBody returns the Lambda response body for a handler response,
// base64-encoding non-text content. It consumes and closes resp.Body. When
// the handler did not set a Content-Type, one is sniffed from the body and
// set on resp.Header to match net/http servers, which apply
// http.DetectContentType on the first Write. Callers must invoke this before
// copying resp.Header into the Lambda response.
//
// A response with a non-identity Content-Encoding (e.g. gzip from a
// compression middleware) carries bytes that are not the media type the
// Content-Type describes, so it is always base64-encoded. Content sniffing
// is skipped whenever Content-Encoding is set, matching net/http servers.
func responseBody(resp *http.Response) (body string, isBase64Encoded bool, err error) {
	defer resp.Body.Close()

	encodings := resp.Header["Content-Encoding"]

	// Fast path for bufferedResponseWriter: avoid allocating and copying the
	// body into an intermediate []byte (and another copy back to string).
	if buffered, ok := resp.Body.(*bufferedBody); ok {
		s := buffered.unreadString()
		if len(s) == 0 {
			return "", false, nil
		}
		if hasNonIdentityEncoding(encodings) {
			return encodeBase64String(s), true, nil
		}
		contentType := resp.Header.Get("Content-Type")
		if contentType == "" && len(encodings) == 0 {
			var sniff [512]byte
			n := copy(sniff[:], s)
			contentType = http.DetectContentType(sniff[:n])
			resp.Header.Set("Content-Type", contentType)
		}
		if isTextContent(contentType) {
			return s, false, nil
		}
		return encodeBase64String(s), true, nil
	}

	bodyBytes, err := readFullBody(resp)
	if err != nil {
		return "", false, fmt.Errorf("failed to read response body: %w", err)
	}
	if len(bodyBytes) == 0 {
		return "", false, nil
	}

	if hasNonIdentityEncoding(encodings) {
		return base64.StdEncoding.EncodeToString(bodyBytes), true, nil
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" && len(encodings) == 0 {
		contentType = http.DetectContentType(bodyBytes)
		resp.Header.Set("Content-Type", contentType)
	}

	if isTextContent(contentType) {
		return string(bodyBytes), false, nil
	}
	return base64.StdEncoding.EncodeToString(bodyBytes), true, nil
}

// encodeBase64String base64-encodes s into a single pre-sized allocation
// without first copying s to a heap []byte.
func encodeBase64String(s string) string {
	var out strings.Builder
	out.Grow(base64.StdEncoding.EncodedLen(len(s)))
	var in [3072]byte // 3 * 1024: exact base64 input quantum
	var enc [4096]byte
	for len(s) > 0 {
		n := copy(in[:], s)
		m := base64.StdEncoding.EncodedLen(n)
		base64.StdEncoding.Encode(enc[:m], in[:n])
		out.Write(enc[:m])
		s = s[n:]
	}
	return out.String()
}

// readFullBody reads the entire response body, sizing the buffer from
// ContentLength when the length is known so large bodies are read in a
// single allocation instead of io.ReadAll's incremental growth. A
// ContentLength of zero falls back to io.ReadAll: hand-built responses
// commonly leave the field unset even when the body is non-empty.
func readFullBody(resp *http.Response) ([]byte, error) {
	if resp.ContentLength <= 0 {
		return io.ReadAll(resp.Body)
	}
	buf := make([]byte, resp.ContentLength)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// isEncodedContent reports whether the response headers declare a
// non-identity Content-Encoding, meaning the body bytes are compressed (or
// otherwise transformed) and cannot be carried as a plain JSON string
// regardless of Content-Type. Content-Encoding may list multiple codings
// (e.g. "gzip, br"); any non-identity coding makes the body binary.
func isEncodedContent(header http.Header) bool {
	return hasNonIdentityEncoding(header["Content-Encoding"])
}

func hasNonIdentityEncoding(values []string) bool {
	for _, value := range values {
		for coding := range strings.SplitSeq(value, ",") {
			coding = strings.TrimSpace(coding)
			if coding != "" && !strings.EqualFold(coding, "identity") {
				return true
			}
		}
	}
	return false
}

// headerValue returns the first value for a header key, preferring
// multi-value headers over single-value headers.
func headerValue(single map[string]string, multi map[string][]string, key string) string {
	if len(multi) > 0 {
		if vals := multi[key]; len(vals) > 0 {
			return vals[0]
		}
		for k, vals := range multi {
			if strings.EqualFold(k, key) && len(vals) > 0 {
				return vals[0]
			}
		}
		return ""
	}
	if v := single[key]; v != "" {
		return v
	}
	for k, v := range single {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

func mergedQueryValues(single map[string]string, multi map[string][]string) url.Values {
	if len(single) == 0 && len(multi) == 0 {
		return nil
	}
	params := make(url.Values, max(len(single), len(multi)))
	for k, v := range single {
		params.Set(k, v)
	}
	for k, vals := range multi {
		if len(vals) == 0 {
			delete(params, k)
			continue
		}
		params[k] = slices.Clone(vals)
	}
	return params
}

func flattenV2Headers(header http.Header) (headers map[string]string, cookies []string) {
	if len(header) == 0 {
		return nil, nil
	}
	headers = make(map[string]string, len(header))
	for k, vals := range header {
		if strings.EqualFold(k, "Set-Cookie") {
			cookies = append(cookies, vals...)
			continue
		}
		headers[strings.ToLower(k)] = strings.Join(vals, ", ")
	}
	if len(headers) == 0 {
		return nil, cookies
	}
	return headers, cookies
}

func lowercaseMultiHeaders(header http.Header, clone bool) map[string][]string {
	if len(header) == 0 {
		return nil
	}
	multi := make(map[string][]string, len(header))
	for k, vals := range header {
		if clone {
			vals = slices.Clone(vals)
		}
		multi[strings.ToLower(k)] = vals
	}
	return multi
}

func addMergedHeaders(req *http.Request, single map[string]string, multi map[string][]string) {
	for k, v := range single {
		req.Header.Set(k, v)
	}
	for k, vals := range multi {
		req.Header.Del(k)
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
}

// isTextContent returns true if the given Content-Type represents text
// content that can be returned as a plain string (not base64-encoded).
func isTextContent(contentType string) bool {
	if contentType == "" {
		return false
	}

	// Strip parameters (e.g. "; charset=utf-8")
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.TrimSpace(strings.ToLower(mediaType))

	if strings.HasPrefix(mediaType, "text/") {
		return true
	}

	switch mediaType {
	case "application/json",
		"application/xml",
		"application/javascript",
		"application/x-www-form-urlencoded":
		return true
	}

	if strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml") {
		return true
	}

	return false
}
