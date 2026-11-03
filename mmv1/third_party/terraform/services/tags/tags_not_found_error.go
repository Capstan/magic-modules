package tags

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-provider-google/google/tpgresource"
	transport_tpg "github.com/hashicorp/terraform-provider-google/google/transport"
	"google.golang.org/api/googleapi"
)

const (
	tagsListPageSize            = 300
	maxListPages                = 100
	maxListVerificationDuration = 30 * time.Second
	maxListPageTimeout          = 10 * time.Second
)

type listCheckResult int

const (
	listCheckInconclusive listCheckResult = iota
	listCheckFound
	listCheckAbsent
	listCheckParentMissing
)

// handleTagsNotFoundError handles 403 responses during Read and Delete for TagKey
// and TagValue. It differentiates between deleted resources (which return an ambiguous
// 403 in Cloud Resource Manager) and true IAM or policy denials, verifying absence via
// a bounded List scan on the parent and failing closed on 403 whenever deletion cannot
// be confirmed.
func handleTagsNotFoundError(d *schema.ResourceData, meta interface{}, err error, collectionKey string) error {
	return handleTagsNotFoundErrorWithBudgets(d, meta, err, collectionKey, maxListVerificationDuration, maxListPageTimeout)
}

func handleTagsNotFoundErrorWithBudgets(d *schema.ResourceData, meta interface{}, err error, collectionKey string, totalTimeout, pageTimeout time.Duration) error {
	if err == nil || d == nil {
		return err
	}
	if d.IsNewResource() {
		log.Printf("[DEBUG] %s %q is newly created; preserving error during post-create Read", collectionKey, d.Id())
		return err
	}

	var gErr *googleapi.Error
	if !errors.As(err, &gErr) || gErr == nil || gErr.Code != 403 {
		return err
	}

	targetName := tagResourceName(d, collectionKey)
	if targetName == "" {
		log.Printf("[DEBUG] %s has empty or invalid target name in state, preserving 403 error", collectionKey)
		return err
	}

	// Step 1: Fast-path IAM and structured non-deletion 403s (0 extra RPCs).
	if !isAmbiguousMissingResource403(gErr, targetName) {
		log.Printf("[DEBUG] %s %q returned non-deletion or structured 403 error, preserving 403 error", collectionKey, targetName)
		return err
	}

	// Step 2: Fail-closed List verification when parent and transport client are present.
	parent, ok := d.Get("parent").(string)
	if !ok || parent == "" || meta == nil {
		log.Printf("[DEBUG] %s %q missing parent or meta in state, preserving 403 error", collectionKey, targetName)
		return err
	}
	config, ok := meta.(*transport_tpg.Config)
	if !ok || config == nil || config.Client == nil {
		log.Printf("[DEBUG] %s %q missing transport config client, preserving 403 error", collectionKey, targetName)
		return err
	}

	billingProject, _ := tpgresource.GetBillingProject(d, config)
	userAgent, uaErr := tpgresource.GenerateUserAgentString(d, config.UserAgent)
	if uaErr != nil {
		userAgent = config.UserAgent
	}

	switch checkResourceExistsViaList(config, billingProject, userAgent, collectionKey, parent, targetName, totalTimeout, pageTimeout) {
	case listCheckAbsent:
		log.Printf("[DEBUG] %s %q absent from CRM parent %q (list verified), mapping 403 to 404", collectionKey, targetName, parent)
		notFoundErr := *gErr
		notFoundErr.Code = 404
		return &notFoundErr
	case listCheckParentMissing:
		// Intentional fail-open trade-off for cascading TagKey+TagValue deletion:
		// when listing tagValues for a tagKeys/{id} parent returns an ambiguous
		// missing-resource 403 on page 0 without ErrorInfo or IAM denial text,
		// treat the TagValue as deleted so refresh/destroy does not wedge after
		// the parent TagKey has already been deleted.
		log.Printf("[WARN] parent %q returned generic missing-resource 403 on list; treating %s %q as deleted and mapping 403 to 404", parent, collectionKey, targetName)
		notFoundErr := *gErr
		notFoundErr.Code = 404
		return &notFoundErr
	case listCheckFound:
		log.Printf("[DEBUG] %s %q exists in CRM parent %q (list verified), preserving 403 error", collectionKey, targetName, parent)
		return err
	default:
		log.Printf("[DEBUG] %s %q list verification inconclusive for parent %q, preserving 403 error", collectionKey, targetName, parent)
		return err
	}
}

func tagResourceName(d *schema.ResourceData, collectionKey string) string {
	if id := d.Id(); id != "" {
		return normalizeTagResourceName(id, collectionKey)
	}
	if nameVal, ok := d.Get("name").(string); ok && nameVal != "" {
		return normalizeTagResourceName(nameVal, collectionKey)
	}
	return ""
}

func normalizeTagResourceName(raw, collectionKey string) string {
	if raw == "" {
		return ""
	}
	if after, hasPrefix := strings.CutPrefix(raw, collectionKey+"/"); hasPrefix {
		if after == "" || strings.Contains(after, "/") {
			return ""
		}
		return collectionKey + "/" + after
	}
	if strings.Contains(raw, "/") {
		return ""
	}
	return collectionKey + "/" + raw
}

func checkResourceExistsViaList(config *transport_tpg.Config, billingProject, userAgent, collectionKey, parent, targetName string, totalTimeout, pageTimeout time.Duration) listCheckResult {
	baseURL := transport_tpg.BaseUrl(Product, config) + collectionKey
	params := map[string]string{
		"parent":   parent,
		"pageSize": strconv.Itoa(tagsListPageSize),
	}
	start := time.Now()
	deadline := start.Add(totalTimeout)
	pageToken := ""

	for page := 0; page < maxListPages; page++ {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			log.Printf("[WARN] List verification timed out for %s under parent %q after %d page(s) (%s)", collectionKey, parent, page, time.Since(start).Round(time.Millisecond))
			return listCheckInconclusive
		}
		reqTimeout := remaining
		if pageTimeout > 0 && pageTimeout < reqTimeout {
			reqTimeout = pageTimeout
		}

		reqURL, urlErr := transport_tpg.AddQueryParams(baseURL, params)
		if urlErr != nil {
			log.Printf("[WARN] Failed to build list URL for %s under parent %q after %s: %T", collectionKey, parent, time.Since(start).Round(time.Millisecond), urlErr)
			return listCheckInconclusive
		}

		res, err := transport_tpg.SendRequest(transport_tpg.SendRequestOptions{
			Config:               cappedTagsListConfig(config, reqTimeout),
			Method:               "GET",
			Project:              billingProject,
			RawURL:               reqURL,
			UserAgent:            userAgent,
			Timeout:              reqTimeout,
			ErrorAbortPredicates: []transport_tpg.RetryErrorPredicateFunc{isTagsListVerificationAbortError},
		})
		if err != nil {
			if page == 0 && collectionKey == "tagValues" && strings.HasPrefix(parent, "tagKeys/") {
				var listGErr *googleapi.Error
				if errors.As(err, &listGErr) && isAmbiguousMissingResource403(listGErr, parent) {
					return listCheckParentMissing
				}
			}
			log.Printf("[WARN] List verification failed for %s under parent %q on page %d after %s: %s", collectionKey, parent, page+1, time.Since(start).Round(time.Millisecond), formatSafeListError(err))
			return listCheckInconclusive
		}

		if res == nil {
			log.Printf("[WARN] List verification for %s under parent %q received empty response map on page %d after %s; failing closed", collectionKey, parent, page+1, time.Since(start).Round(time.Millisecond))
			return listCheckInconclusive
		}

		if rawVal, exists := res[collectionKey]; exists && rawVal != nil {
			rawItems, ok := rawVal.([]interface{})
			if !ok {
				log.Printf("[WARN] List verification for %s under parent %q expected array on page %d after %s, got %T; failing closed", collectionKey, parent, page+1, time.Since(start).Round(time.Millisecond), rawVal)
				return listCheckInconclusive
			}
			for _, rawItem := range rawItems {
				itemMap, ok := rawItem.(map[string]interface{})
				if !ok {
					log.Printf("[WARN] List verification for %s under parent %q expected object item on page %d after %s, got %T; failing closed", collectionKey, parent, page+1, time.Since(start).Round(time.Millisecond), rawItem)
					return listCheckInconclusive
				}
				name, ok := itemMap["name"].(string)
				if !ok || name == "" {
					log.Printf("[WARN] List verification for %s under parent %q expected non-empty string name on page %d after %s, got %T; failing closed",
						collectionKey, parent, page+1, time.Since(start).Round(time.Millisecond), itemMap["name"])
					return listCheckInconclusive
				}
				if name == targetName {
					return listCheckFound
				}
			}
		}

		rawToken, hasToken := res["nextPageToken"]
		if !hasToken || rawToken == nil {
			return listCheckAbsent
		}
		nextPageToken, ok := rawToken.(string)
		if !ok {
			log.Printf("[WARN] List verification for %s under parent %q expected string nextPageToken on page %d after %s, got %T; failing closed", collectionKey, parent, page+1, time.Since(start).Round(time.Millisecond), rawToken)
			return listCheckInconclusive
		}
		if nextPageToken == "" {
			return listCheckAbsent
		}
		if nextPageToken == pageToken {
			log.Printf("[WARN] List verification for %s under parent %q detected repeating nextPageToken on page %d after %s; failing closed", collectionKey, parent, page+1, time.Since(start).Round(time.Millisecond))
			return listCheckInconclusive
		}
		pageToken = nextPageToken
		params["pageToken"] = pageToken
	}

	log.Printf("[WARN] List verification for %s under parent %q exceeded max pages (%d) after %s; failing closed", collectionKey, parent, maxListPages, time.Since(start).Round(time.Millisecond))
	return listCheckInconclusive
}

func cappedTagsListConfig(config *transport_tpg.Config, timeout time.Duration) *transport_tpg.Config {
	copiedConfig := *config
	copiedClient := *config.Client
	if copiedClient.Timeout <= 0 || timeout < copiedClient.Timeout {
		copiedClient.Timeout = timeout
	}
	copiedConfig.Client = &copiedClient
	return &copiedConfig
}

func isTagsListVerificationAbortError(err error) (bool, string) {
	if err != nil {
		return true, "tags list verification fails closed without outer retries"
	}
	return false, ""
}

func formatSafeListError(err error) string {
	var gErr *googleapi.Error
	if errors.As(err, &gErr) && gErr != nil {
		return fmt.Sprintf("HTTP %d: %q", gErr.Code, gErr.Message)
	}
	return fmt.Sprintf("%T", err)
}

func isAmbiguousMissingResource403(gErr *googleapi.Error, targetName string) bool {
	return gErr != nil &&
		gErr.Code == 403 &&
		!strings.Contains(gErr.Message, "Permission 'resourcemanager.") &&
		!hasErrorInfoReason(gErr) &&
		isMissingResource403(gErr, targetName)
}

func hasErrorInfoReason(gErr *googleapi.Error) bool {
	if gErr == nil {
		return false
	}
	for _, detail := range gErr.Details {
		detailMap, ok := detail.(map[string]interface{})
		if !ok {
			continue
		}
		detailType, ok := detailMap["@type"].(string)
		if !ok || detailType != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		if reason, ok := detailMap["reason"].(string); ok && strings.TrimSpace(reason) != "" {
			return true
		}
	}
	return false
}

func isMissingResource403(gErr *googleapi.Error, targetName string) bool {
	if gErr == nil || targetName == "" {
		return false
	}
	expectedMsg := fmt.Sprintf("Permission denied on resource '%s' (or it may not exist).", targetName)
	return strings.Contains(gErr.Message, expectedMsg)
}
