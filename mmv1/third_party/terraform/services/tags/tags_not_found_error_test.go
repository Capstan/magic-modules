package tags

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	transport_tpg "github.com/hashicorp/terraform-provider-google/google/transport"
	"google.golang.org/api/googleapi"
)

func newTagsTestConfig(t *testing.T, handler http.HandlerFunc) (*transport_tpg.Config, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return &transport_tpg.Config{
		CustomEndpoints: map[string]string{Product.CustomEndpointField: server.URL + "/"},
		Client:          server.Client(),
		SleepUnit:       time.Millisecond,
	}, &calls
}

func writeJSONResponse(t *testing.T, w http.ResponseWriter, status int, payload interface{}) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Errorf("encoding JSON response: %v", err)
	}
}

func writeAPIError(t *testing.T, w http.ResponseWriter, status int, msg, reason string) {
	t.Helper()
	errObj := map[string]interface{}{"code": status, "message": msg}
	if reason != "" {
		errObj["details"] = []interface{}{map[string]interface{}{
			"@type":  "type.googleapis.com/google.rpc.ErrorInfo",
			"reason": reason,
		}}
	}
	writeJSONResponse(t, w, status, map[string]interface{}{"error": errObj})
}

func writeRawResponse(t *testing.T, w http.ResponseWriter, status int, contentType, body string) {
	t.Helper()
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(status)
	if body != "" {
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("writing raw response: %v", err)
		}
	}
}

func newTagResourceData(t *testing.T, collectionKey, id string, attrs map[string]interface{}) *schema.ResourceData {
	t.Helper()
	s := ResourceTagsTagKey().Schema
	if collectionKey == "tagValues" {
		s = ResourceTagsTagValue().Schema
	}
	d := schema.TestResourceDataRaw(t, s, attrs)
	d.SetId(id)
	return d
}

func missingResource403(targetName string) *googleapi.Error {
	return &googleapi.Error{
		Code:    403,
		Message: fmt.Sprintf("Permission denied on resource '%s' (or it may not exist).", targetName),
	}
}

func jsonHandler(status int, payload interface{}) func(*testing.T, http.ResponseWriter, int32) {
	return func(t *testing.T, w http.ResponseWriter, _ int32) { writeJSONResponse(t, w, status, payload) }
}

func err403Handler(msg, reason string) func(*testing.T, http.ResponseWriter, int32) {
	return func(t *testing.T, w http.ResponseWriter, _ int32) {
		writeAPIError(t, w, http.StatusForbidden, msg, reason)
	}
}

func rawHandler(status int, contentType, body string) func(*testing.T, http.ResponseWriter, int32) {
	return func(t *testing.T, w http.ResponseWriter, _ int32) {
		writeRawResponse(t, w, status, contentType, body)
	}
}

func assertAPIErrorCode(t *testing.T, gotErr error, wantCode int) {
	t.Helper()
	var gErr *googleapi.Error
	if !errors.As(gotErr, &gErr) || gErr == nil || gErr.Code != wantCode {
		t.Fatalf("error = %v, want *googleapi.Error with Code %d", gotErr, wantCode)
	}
}

func TestHandleTagsNotFoundError_ListVerification(t *testing.T) {
	tests := []struct {
		name           string
		collectionKey  string
		parent         string
		id             string
		numericName    string
		wrapErr        bool
		handler        func(t *testing.T, r *http.Request, w http.ResponseWriter, call int32)
		wantCode       int
		wantCalls      int32
		clearWithNotFn bool
	}{
		{
			name:           "single_page_empty_slice_maps_404_non_mutating",
			collectionKey:  "tagKeys",
			parent:         "organizations/123",
			id:             "tagKeys/456",
			numericName:    "456",
			wantCode:       404,
			wantCalls:      1,
			clearWithNotFn: true,
			handler: func(t *testing.T, r *http.Request, w http.ResponseWriter, _ int32) {
				if r.Method != http.MethodGet || r.URL.Path != "/tagKeys" {
					t.Errorf("request = %s %s, want GET /tagKeys", r.Method, r.URL.Path)
				}
				if got := r.URL.Query().Get("parent"); got != "organizations/123" {
					t.Errorf("parent query = %q, want organizations/123", got)
				}
				if got := r.URL.Query().Get("pageSize"); got != strconv.Itoa(tagsListPageSize) {
					t.Errorf("pageSize query = %q, want %d", got, tagsListPageSize)
				}
				writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{}, "nextPageToken": ""})
			},
		},
		{
			name:          "proto3_omitted_slice_maps_404",
			collectionKey: "tagKeys",
			parent:        "projects/my-project",
			id:            "tagKeys/456",
			numericName:   "456",
			wantCode:      404,
			wantCalls:     1,
			handler: func(t *testing.T, r *http.Request, w http.ResponseWriter, _ int32) {
				if got := r.URL.Query().Get("parent"); got != "projects/my-project" {
					t.Errorf("parent query = %q, want projects/my-project", got)
				}
				writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{})
			},
		},
		{
			name:          "parent_with_special_chars_query_escaped",
			collectionKey: "tagKeys",
			parent:        "organizations/123&extra+space",
			id:            "tagKeys/456",
			numericName:   "456",
			wantCode:      404,
			wantCalls:     1,
			handler: func(t *testing.T, r *http.Request, w http.ResponseWriter, _ int32) {
				if got := r.URL.Query().Get("parent"); got != "organizations/123&extra+space" {
					t.Errorf("parent query = %q, want organizations/123&extra+space", got)
				}
				writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{})
			},
		},
		{
			name:          "multi_page_absent_wrapped_error_maps_404",
			collectionKey: "tagKeys",
			parent:        "organizations/123",
			id:            "tagKeys/456",
			numericName:   "456",
			wrapErr:       true,
			wantCode:      404,
			wantCalls:     2,
			handler: func(t *testing.T, r *http.Request, w http.ResponseWriter, call int32) {
				if call == 1 {
					writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{
						"tagKeys":       []interface{}{map[string]interface{}{"name": "tagKeys/999"}},
						"nextPageToken": "page-2",
					})
					return
				}
				if got := r.URL.Query().Get("pageToken"); got != "page-2" {
					t.Errorf("pageToken = %q, want page-2", got)
				}
				writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{map[string]interface{}{"name": "tagKeys/888"}}})
			},
		},
		{
			name:          "found_on_page_1_early_exit",
			collectionKey: "tagKeys",
			parent:        "organizations/123",
			id:            "tagKeys/456",
			numericName:   "456",
			wantCode:      403,
			wantCalls:     1,
			handler: func(t *testing.T, _ *http.Request, w http.ResponseWriter, _ int32) {
				writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{
					"tagKeys":       []interface{}{map[string]interface{}{"name": "tagKeys/456"}},
					"nextPageToken": "token2",
				})
			},
		},
		{
			name:          "multi_page_found_on_page_2_preserves_403",
			collectionKey: "tagKeys",
			parent:        "organizations/123",
			id:            "tagKeys/456",
			numericName:   "456",
			wrapErr:       true,
			wantCode:      403,
			wantCalls:     2,
			handler: func(t *testing.T, _ *http.Request, w http.ResponseWriter, call int32) {
				if call == 1 {
					writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{
						"tagKeys":       []interface{}{map[string]interface{}{"name": "tagKeys/999"}},
						"nextPageToken": "page-2",
					})
					return
				}
				writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{map[string]interface{}{"name": "tagKeys/456"}}})
			},
		},
		{
			name:          "tag_value_absent_maps_404",
			collectionKey: "tagValues",
			parent:        "tagKeys/123",
			id:            "tagValues/789",
			numericName:   "789",
			wantCode:      404,
			wantCalls:     1,
			handler: func(t *testing.T, r *http.Request, w http.ResponseWriter, _ int32) {
				if r.Method != http.MethodGet || r.URL.Path != "/tagValues" {
					t.Errorf("request = %s %s, want GET /tagValues", r.Method, r.URL.Path)
				}
				writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{"tagValues": []interface{}{}})
			},
		},
		{
			name:          "tag_value_missing_parent_tag_key_page0_maps_404",
			collectionKey: "tagValues",
			parent:        "tagKeys/123",
			id:            "tagValues/789",
			numericName:   "789",
			wantCode:      404,
			wantCalls:     1,
			handler: func(t *testing.T, _ *http.Request, w http.ResponseWriter, _ int32) {
				writeAPIError(t, w, http.StatusForbidden, "Permission denied on resource 'tagKeys/123' (or it may not exist).", "")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var callSeq atomic.Int32
			config, calls := newTagsTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
				tc.handler(t, r, w, callSeq.Add(1))
			})
			d := newTagResourceData(t, tc.collectionKey, tc.id, map[string]interface{}{"parent": tc.parent, "name": tc.numericName})
			inner := missingResource403(tc.id)
			var err error = inner
			if tc.wrapErr {
				err = fmt.Errorf("reading %s: %w", tc.id, inner)
			}

			resErr := handleTagsNotFoundError(d, config, err, tc.collectionKey)
			assertAPIErrorCode(t, resErr, tc.wantCode)
			if inner.Code != 403 {
				t.Fatalf("input *googleapi.Error mutated: Code = %d, want 403", inner.Code)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("list calls = %d, want %d", got, tc.wantCalls)
			}
			if tc.clearWithNotFn {
				if nfErr := transport_tpg.HandleNotFoundError(resErr, d, tc.id); nfErr != nil {
					t.Fatalf("HandleNotFoundError = %v, want nil", nfErr)
				}
				if d.Id() != "" {
					t.Fatalf("d.Id() = %q, want empty after HandleNotFoundError", d.Id())
				}
			}
		})
	}
}

func TestHandleTagsNotFoundError_FailClosedListFailures(t *testing.T) {
	tests := []struct {
		name          string
		collectionKey string
		parent        string
		target        string
		wantCalls     int32
		handler       func(t *testing.T, w http.ResponseWriter, call int32)
	}{
		{
			name: "tag_value_list_403_on_page1_fails_closed", collectionKey: "tagValues", parent: "tagKeys/123", target: "tagValues/789", wantCalls: 2,
			handler: func(t *testing.T, w http.ResponseWriter, call int32) {
				if call == 1 {
					writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{
						"tagValues":     []interface{}{map[string]interface{}{"name": "tagValues/111"}},
						"nextPageToken": "p2",
					})
					return
				}
				writeAPIError(t, w, http.StatusForbidden, "Permission denied on resource 'tagKeys/123' (or it may not exist).", "")
			},
		},
		{name: "tag_value_list_403_wrong_parent_fails_closed", collectionKey: "tagValues", parent: "tagKeys/123", target: "tagValues/789", wantCalls: 1, handler: err403Handler("Permission denied on resource 'tagKeys/999' (or it may not exist).", "")},
		{name: "tag_value_list_403_vpcsc_errorinfo_fails_closed", collectionKey: "tagValues", parent: "tagKeys/123", target: "tagValues/789", wantCalls: 1, handler: err403Handler("Permission denied on resource 'tagKeys/123' (or it may not exist).", "SECURITY_POLICY_VIOLATED")},
		{name: "tag_value_list_403_iam_errorinfo_fails_closed", collectionKey: "tagValues", parent: "tagKeys/123", target: "tagValues/789", wantCalls: 1, handler: err403Handler("Permission denied on resource 'tagKeys/123' (or it may not exist).", "IAM_PERMISSION_DENIED")},
		{name: "tag_value_list_403_iam_message_fails_closed", collectionKey: "tagValues", parent: "tagKeys/123", target: "tagValues/789", wantCalls: 1, handler: err403Handler("Permission 'resourcemanager.tagValues.list' denied on resource '//cloudresourcemanager.googleapis.com/tagKeys/123' (or it may not exist).", "")},
		{name: "tag_value_non_tagkeys_parent_fails_closed", collectionKey: "tagValues", parent: "organizations/123", target: "tagValues/789", wantCalls: 1, handler: err403Handler("Permission denied on resource 'organizations/123' (or it may not exist).", "")},
		{name: "tag_key_list_403_generic_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 1, handler: err403Handler("Permission denied on resource 'organizations/123' (or it may not exist).", "")},
		{name: "malformed_html_body_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 1, handler: rawHandler(http.StatusOK, "text/html", "<html>oops</html>")},
		{name: "truncated_json_body_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 1, handler: rawHandler(http.StatusOK, "application/json", `{"tagKeys": [`)},
		{name: "http_204_nil_res_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 1, handler: rawHandler(http.StatusNoContent, "", "")},
		{name: "wrong_collection_type_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 1, handler: jsonHandler(http.StatusOK, map[string]interface{}{"tagKeys": "not-a-slice"})},
		{name: "wrong_item_type_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 1, handler: jsonHandler(http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{"bad-item"}})},
		{name: "wrong_item_name_type_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 1, handler: jsonHandler(http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{map[string]interface{}{"name": 123}}})},
		{name: "missing_item_name_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 1, handler: jsonHandler(http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{map[string]interface{}{}}})},
		{name: "empty_item_name_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 1, handler: jsonHandler(http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{map[string]interface{}{"name": ""}}})},
		{name: "wrong_next_page_token_type_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 1, handler: jsonHandler(http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{}, "nextPageToken": 123})},
		{name: "repeating_next_page_token_stops_and_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: 2, handler: jsonHandler(http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{}, "nextPageToken": "same"})},
		{
			name: "page_cap_exceeded_fails_closed", collectionKey: "tagKeys", parent: "organizations/123", target: "tagKeys/456", wantCalls: maxListPages,
			handler: func(t *testing.T, w http.ResponseWriter, call int32) {
				writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{}, "nextPageToken": fmt.Sprintf("page-%d", call+1)})
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var callSeq atomic.Int32
			config, calls := newTagsTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
				tc.handler(t, w, callSeq.Add(1))
			})
			d := newTagResourceData(t, tc.collectionKey, tc.target, map[string]interface{}{"parent": tc.parent})
			resErr := handleTagsNotFoundError(d, config, missingResource403(tc.target), tc.collectionKey)
			assertAPIErrorCode(t, resErr, 403)
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("list calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestHandleTagsNotFoundError_TransientErrorsAndRetries(t *testing.T) {
	for _, statusCode := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("plain_HTTP_%d", statusCode), func(t *testing.T) {
			config, calls := newTagsTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
				writeAPIError(t, w, statusCode, "transient", "")
			})
			config.Client.Timeout = 120 * time.Second
			d := newTagResourceData(t, "tagKeys", "tagKeys/456", map[string]interface{}{"parent": "organizations/123"})

			resErr := handleTagsNotFoundErrorWithBudgets(d, config, missingResource403("tagKeys/456"), "tagKeys", time.Second, 500*time.Millisecond)
			assertAPIErrorCode(t, resErr, 403)
			if got := calls.Load(); got != 1 {
				t.Fatalf("list calls = %d, want 1 (outer retry aborted)", got)
			}
			if config.Client.Timeout != 120*time.Second {
				t.Fatalf("config.Client.Timeout mutated to %s, want 120s", config.Client.Timeout)
			}
		})
	}

	for _, statusCode := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("retry_transport_HTTP_%d_bounded", statusCode), func(t *testing.T) {
			config, calls := newTagsTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
				writeAPIError(t, w, statusCode, "transient", "")
			})
			config.Client = &http.Client{
				Transport: transport_tpg.NewTransportWithDefaultRetries(config.Client.Transport),
				Timeout:   120 * time.Second,
			}
			d := newTagResourceData(t, "tagKeys", "tagKeys/456", map[string]interface{}{"parent": "organizations/123"})

			start := time.Now()
			resErr := handleTagsNotFoundErrorWithBudgets(d, config, missingResource403("tagKeys/456"), "tagKeys", 200*time.Millisecond, 100*time.Millisecond)
			elapsed := time.Since(start)

			assertAPIErrorCode(t, resErr, 403)
			if got := calls.Load(); got < 1 {
				t.Fatalf("list calls = %d, want >= 1", got)
			}
			if elapsed >= 500*time.Millisecond {
				t.Fatalf("elapsed = %s, want < 500ms", elapsed)
			}
			if config.Client.Timeout != 120*time.Second {
				t.Fatalf("config.Client.Timeout mutated to %s, want 120s", config.Client.Timeout)
			}
		})
	}

	t.Run("slow_server_aborts_on_page_timeout", func(t *testing.T) {
		config, calls := newTagsTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		})
		config.Client.Timeout = 120 * time.Second
		d := newTagResourceData(t, "tagKeys", "tagKeys/456", map[string]interface{}{"parent": "organizations/123"})

		start := time.Now()
		resErr := handleTagsNotFoundErrorWithBudgets(d, config, missingResource403("tagKeys/456"), "tagKeys", 200*time.Millisecond, 30*time.Millisecond)
		elapsed := time.Since(start)

		assertAPIErrorCode(t, resErr, 403)
		if got := calls.Load(); got != 1 {
			t.Fatalf("list calls = %d, want 1", got)
		}
		if elapsed >= 150*time.Millisecond {
			t.Fatalf("elapsed = %s, want < 150ms", elapsed)
		}
	})
}

func TestFormatSafeListError(t *testing.T) {
	uErr := &url.Error{
		Op:  "Get",
		URL: "https://cloudresourcemanager.googleapis.com/v3/tagKeys?parent=organizations%2F123&pageToken=secret-token",
		Err: errors.New("dial tcp timeout"),
	}
	if got := formatSafeListError(uErr); got != "*url.Error" || strings.Contains(got, "pageToken") || strings.Contains(got, "secret-token") {
		t.Fatalf("formatSafeListError(url.Error) = %q, want *url.Error without URL/pageToken", got)
	}

	gErr := &googleapi.Error{Code: 403, Message: "Permission denied", Body: `{"secret":"sensitive-body"}`}
	if got := formatSafeListError(gErr); got != `HTTP 403: "Permission denied"` || strings.Contains(got, "sensitive-body") {
		t.Fatalf("formatSafeListError(googleapi.Error) = %q, want HTTP 403 without Body", got)
	}
}

func TestHandleTagsNotFoundError_GuardsAndFastPaths(t *testing.T) {
	dValid := newTagResourceData(t, "tagKeys", "tagKeys/456", map[string]interface{}{"parent": "organizations/123", "name": "456"})

	if got := handleTagsNotFoundError(dValid, nil, nil, "tagKeys"); got != nil {
		t.Fatalf("nil err = %v, want nil", got)
	}
	non403 := &googleapi.Error{Code: 500, Message: "internal"}
	if got := handleTagsNotFoundError(nil, nil, non403, "tagKeys"); got != non403 {
		t.Fatalf("nil ResourceData = %v, want %v", got, non403)
	}
	plainErr := errors.New("network error")
	if got := handleTagsNotFoundError(dValid, nil, plainErr, "tagKeys"); !errors.Is(got, plainErr) {
		t.Fatalf("non-googleapi error = %v, want %v", got, plainErr)
	}
	if got := handleTagsNotFoundError(dValid, nil, non403, "tagKeys"); got != non403 {
		t.Fatalf("500 error = %v, want %v", got, non403)
	}

	for _, tc := range []struct {
		name string
		meta interface{}
	}{
		{name: "nil_meta_fails_closed", meta: nil},
		{name: "wrong_meta_type_fails_closed", meta: "invalid-meta"},
		{name: "nil_client_fails_closed", meta: &transport_tpg.Config{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertAPIErrorCode(t, handleTagsNotFoundError(dValid, tc.meta, missingResource403("tagKeys/456"), "tagKeys"), 403)
		})
	}

	tests := []struct {
		name  string
		id    string
		attrs map[string]interface{}
		isNew bool
		err   error
	}{
		{name: "new_resource_skips_list", id: "tagKeys/456", attrs: map[string]interface{}{"parent": "organizations/123"}, isNew: true, err: missingResource403("tagKeys/456")},
		{name: "empty_target_fails_closed", id: "", attrs: map[string]interface{}{"parent": "organizations/123"}, err: missingResource403("tagKeys/456")},
		{name: "trailing_slash_target_fails_closed", id: "tagKeys/", attrs: map[string]interface{}{"parent": "organizations/123", "name": "456"}, err: missingResource403("tagKeys/456")},
		{name: "multi_segment_target_fails_closed", id: "tagKeys/456/extra", attrs: map[string]interface{}{"parent": "organizations/123"}, err: missingResource403("tagKeys/456")},
		{name: "empty_parent_fails_closed", id: "tagKeys/456", attrs: map[string]interface{}{"name": "456"}, err: missingResource403("tagKeys/456")},
		{
			name: "fast_path_iam_errorinfo", id: "tagKeys/456", attrs: map[string]interface{}{"parent": "organizations/123", "name": "456"},
			err: &googleapi.Error{
				Code:    403,
				Message: "Permission denied on resource 'tagKeys/456' (or it may not exist).",
				Details: []interface{}{map[string]interface{}{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "IAM_PERMISSION_DENIED"}},
			},
		},
		{
			name: "fast_path_iam_message", id: "tagKeys/456", attrs: map[string]interface{}{"parent": "organizations/123", "name": "456"},
			err: &googleapi.Error{
				Code:    403,
				Message: "Permission 'resourcemanager.tagKeys.get' denied on resource '//cloudresourcemanager.googleapis.com/tagKeys/456' (or it may not exist).",
			},
		},
		{
			name: "fast_path_vpcsc_errorinfo", id: "tagKeys/456", attrs: map[string]interface{}{"parent": "organizations/123", "name": "456"},
			err: &googleapi.Error{
				Code:    403,
				Message: "Permission denied on resource 'tagKeys/456' (or it may not exist).",
				Details: []interface{}{map[string]interface{}{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "SECURITY_POLICY_VIOLATED"}},
			},
		},
		{name: "fast_path_unrelated_403_message", id: "tagKeys/456", attrs: map[string]interface{}{"parent": "organizations/123", "name": "456"}, err: &googleapi.Error{Code: 403, Message: "Caller lacks access."}},
		{name: "fast_path_mismatched_target_name", id: "tagKeys/456", attrs: map[string]interface{}{"parent": "organizations/123", "name": "456"}, err: missingResource403("tagKeys/999")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config, calls := newTagsTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected List request on guard/fast-path case %s", tc.name)
				w.WriteHeader(http.StatusForbidden)
			})
			d := newTagResourceData(t, "tagKeys", tc.id, tc.attrs)
			if tc.isNew {
				d.MarkNewResource()
			}
			resErr := handleTagsNotFoundError(d, config, tc.err, "tagKeys")
			assertAPIErrorCode(t, resErr, 403)
			if calls.Load() != 0 {
				t.Fatalf("expected 0 list calls, got %d", calls.Load())
			}
		})
	}
}

func TestHandleTagsNotFoundError_TargetNameFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		id    string
		attrs map[string]interface{}
	}{
		{name: "bare_numeric_id", id: "456", attrs: map[string]interface{}{"parent": "organizations/123"}},
		{name: "empty_id_falls_back_to_numeric_name", id: "", attrs: map[string]interface{}{"parent": "organizations/123", "name": "456"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, calls := newTagsTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSONResponse(t, w, http.StatusOK, map[string]interface{}{"tagKeys": []interface{}{}})
			})
			d := newTagResourceData(t, "tagKeys", tc.id, tc.attrs)
			resErr := handleTagsNotFoundError(d, config, missingResource403("tagKeys/456"), "tagKeys")
			assertAPIErrorCode(t, resErr, 404)
			if calls.Load() != 1 {
				t.Fatalf("list calls = %d, want 1", calls.Load())
			}
		})
	}
}
