package upload

type hmesEventNotifyRequest struct {
	EventID             string `json:"event_id"`
	SubscriptionID      string `json:"subscription_id"`
	SubscriptionVersion string `json:"subscription_version"`
	PayloadRef          string `json:"payload_ref,omitempty"`
	EmptyResult         bool   `json:"empty_result"`
}

type BirthdayMonitorMirror struct {
	SubscriptionID      string   `json:"subscription_id"`
	SubscriptionVersion string   `json:"subscription_version"`
	Region              string   `json:"region"`
	UID                 string   `json:"uid"`
	Materials           []string `json:"materials"`
	MaterialIDs         []int    `json:"material_ids"`
	ExpiresAt           int64    `json:"expires_at"`
	NotifyEmpty         bool     `json:"notify_empty"`
	// Binding is set by RegisterBirthdayMonitor, never by the caller. It is
	// missing in monitors that an earlier release registered.
	Binding *BirthdayMonitorBinding `json:"binding,omitempty"`
}

// BirthdayMonitorBinding is the game account binding a monitor was registered
// for. The zero value stands for an account that nobody had verified.
type BirthdayMonitorBinding struct {
	ID      int    `json:"id"`
	OwnerID string `json:"owner_id"`
}

type BirthdayMonitorSubscriptionIndex struct {
	SubscriptionID string `json:"subscription_id"`
	MonitorKey     string `json:"monitor_key"`
	Region         string `json:"region"`
	UID            string `json:"uid"`
}

type BirthdayMonitorEvent struct {
	EventID             string         `json:"event_id"`
	SubscriptionID      string         `json:"subscription_id"`
	SubscriptionVersion string         `json:"subscription_version"`
	PayloadRef          string         `json:"payload_ref,omitempty"`
	Region              string         `json:"region"`
	UID                 string         `json:"uid"`
	MatchedMaterialIDs  []int          `json:"matched_material_ids"`
	EmptyResult         bool           `json:"empty_result"`
	FilteredPayload     map[string]any `json:"filtered_payload,omitempty"`
	UploadTime          int64          `json:"upload_time"`
	CreatedAt           int64          `json:"created_at"`
}
