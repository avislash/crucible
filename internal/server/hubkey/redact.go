package hubkey

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/avislash/crucible/internal/event"
)

// emailPattern matches an email address in free text. It is deliberately
// broad: an address anywhere in a request, response or event is replaced by a
// stable pseudonym before storage.
var emailPattern = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}`)

// decodeJSON decodes one JSON value, keeping numbers exact.
func decodeJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// RedactRequest applies secret redaction, email pseudonyms and the metadata
// user-id pseudonyms to a request or event object in place.
func RedactRequest(obj map[string]any, key *PayloadKey) {
	if metadata, ok := obj["metadata"].(map[string]any); ok {
		if userID, ok := metadata["user_id"].(string); ok {
			metadata["user_id"] = PseudonymizeUserID(userID, key)
		}
	}
	RedactAny(obj, key)
}

// PseudonymizeUserID replaces account_uuid and device_id inside the
// metadata.user_id JSON string. Other fields are kept unchanged. An id already
// carrying the pseudonym shape is left alone, so a second pass is idempotent.
func PseudonymizeUserID(raw string, key *PayloadKey) string {
	value, err := decodeJSON([]byte(raw))
	if err != nil {
		return raw
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return raw
	}
	if id, ok := obj["account_uuid"].(string); ok && id != "" {
		obj["account_uuid"] = key.PseudonymAccountID(id)
	}
	if id, ok := obj["device_id"].(string); ok && id != "" {
		obj["device_id"] = key.PseudonymDeviceID(id)
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return string(encoded)
}

// RedactAny recursively redacts strings, replacing secret-shaped values and
// pseudonymizing email addresses. Map keys get the same treatment as string
// values: a secret-shaped key is masked and an email-shaped key is
// pseudonymized before the block is hashed. Keys that collide after masking
// are kept apart by a stable numeric suffix.
func RedactAny(value any, key *PayloadKey) any {
	switch v := value.(type) {
	case string:
		return key.RedactString(v)
	case map[string]any:
		RedactMapKeys(v, key)
		for name := range v {
			v[name] = RedactAny(v[name], key)
		}
		return v
	case []any:
		for i := range v {
			v[i] = RedactAny(v[i], key)
		}
		return v
	default:
		return value
	}
}

// RedactMapKeys renames a map's keys in place, applying the same secret masking
// and email pseudonymization as to string values. Keys are visited in sorted
// order so the same input always produces the same names, and therefore the
// same block hashes. When two keys mask to the same name, the later one keeps
// its own entry under "#2", "#3", and so on instead of silently overwriting
// the earlier one.
func RedactMapKeys(v map[string]any, key *PayloadKey) {
	if len(v) == 0 {
		return
	}

	names := make([]string, 0, len(v))
	for name := range v {
		names = append(names, name)
	}
	sort.Strings(names)

	renamed := make(map[string]any, len(v))
	used := make(map[string]struct{}, len(v))
	for _, name := range names {
		masked := key.RedactString(name)
		candidate := masked
		for suffix := 2; ; suffix++ {
			if _, taken := used[candidate]; !taken {
				break
			}
			candidate = fmt.Sprintf("%s#%d", masked, suffix)
		}
		used[candidate] = struct{}{}
		renamed[candidate] = v[name]
	}

	for name := range v {
		delete(v, name)
	}
	for name, value := range renamed {
		v[name] = value
	}
}

// RedactString applies secret redaction and then email pseudonymization to s.
// It is idempotent: an email already in pseudonym.invalid is not hashed again.
func (k *PayloadKey) RedactString(s string) string {
	return k.PseudonymizeEmails(event.RedactString(s))
}

// PseudonymizeEmails replaces every email address in s with its stable
// pseudonym, leaving addresses already in pseudonym.invalid unchanged.
func (k *PayloadKey) PseudonymizeEmails(s string) string {
	return emailPattern.ReplaceAllStringFunc(s, func(match string) string {
		if isPseudonymEmail(match) {
			return match
		}
		return k.PseudonymEmail(match)
	})
}

// isPseudonymEmail reports whether addr belongs to the pseudonym.invalid
// domain.
func isPseudonymEmail(addr string) bool {
	at := strings.LastIndexByte(addr, '@')
	if at < 0 || at == len(addr)-1 {
		return false
	}
	domain := strings.ToLower(addr[at+1:])
	return domain == "pseudonym.invalid" || strings.HasSuffix(domain, ".pseudonym.invalid")
}

// pseudonymizeMetadataUserIDs walks a JSON value and replaces account_uuid and
// device_id inside every metadata.user_id JSON string (or direct account_uuid /
// device_id string field) it finds.
func pseudonymizeMetadataUserIDs(value any, key *PayloadKey) {
	switch v := value.(type) {
	case map[string]any:
		if userID, ok := v["user_id"].(string); ok {
			v["user_id"] = PseudonymizeUserID(userID, key)
		}
		if id, ok := v["account_uuid"].(string); ok && id != "" {
			v["account_uuid"] = key.PseudonymAccountID(id)
		}
		if id, ok := v["device_id"].(string); ok && id != "" {
			v["device_id"] = key.PseudonymDeviceID(id)
		}
		for _, child := range v {
			pseudonymizeMetadataUserIDs(child, key)
		}
	case []any:
		for _, child := range v {
			pseudonymizeMetadataUserIDs(child, key)
		}
	}
}

// SanitizeEvent applies secret redaction and pseudonymization to an event
// before it is stored: every string value and map key in Data, metadata
// user-id account_uuid/device_id values, and Target. It is idempotent.
func SanitizeEvent(ev *event.Event, key *PayloadKey) {
	if ev == nil || key == nil {
		return
	}
	if ev.Data != nil {
		pseudonymizeMetadataUserIDs(ev.Data, key)
		RedactRequest(ev.Data, key)
	}
	ev.Target = key.RedactString(ev.Target)
}
