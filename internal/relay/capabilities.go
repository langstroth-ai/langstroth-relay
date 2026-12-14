package relay

import "net/http"

// GET /v1/capabilities tells a client which optional features this relay
// serves, so it can use them without probing routes for a 404. Like
// /v1/health it needs no access token, and it is content-free: it describes
// the relay build and its configuration, never a workspace, tenant or caller.
//
//	{"apiVersion":"v1","sseTypes":["env","presence"],"batchPush":true,"notify":"inprocess",
//	 "limits":{"maxBodyBytes":4194304,"envelopePageMaxCount":1000,
//	           "envelopePageMaxBytes":4194304,"batchMaxEnvelopes":100}}
//
//   - apiVersion: the route family ("v1").
//   - sseTypes: the event types GET /v1/workspaces/{id}/events?types=...
//     delivers (events.go). "env" is the envelope nudge, data: {"seq":N} on
//     every new envelope, and the only type sent without ?types=; "presence"
//     is `event: presence` frames on presence-slot changes and on device
//     streams opening and closing.
//   - batchPush: POST /v1/workspaces/{id}/envelopes:batch is served.
//   - notify: how event streams learn of changes: "postgres" (writes through
//     any relay process sharing this database wake every stream, over
//     LISTEN/NOTIFY, and the link is up and verified), "inprocess" (only
//     writes made through this relay process wake its streams) or "none".
//   - limits: maxBodyBytes caps any JSON request body (a batch included);
//     envelopePageMaxCount and envelopePageMaxBytes bound one page of
//     GET /envelopes; batchMaxEnvelopes caps the items of one batch (100,
//     or less when the relay's write-rate bursts are set lower).
//
// New fields may be added; clients ignore the ones they don't know.

type capabilitiesLimits struct {
	MaxBodyBytes         int64 `json:"maxBodyBytes"`
	EnvelopePageMaxCount int   `json:"envelopePageMaxCount"`
	EnvelopePageMaxBytes int   `json:"envelopePageMaxBytes"`
	BatchMaxEnvelopes    int   `json:"batchMaxEnvelopes,omitempty"`
}

type capabilitiesResp struct {
	APIVersion string             `json:"apiVersion"`
	SSETypes   []string           `json:"sseTypes"`
	BatchPush  bool               `json:"batchPush"`
	Notify     string             `json:"notify"`
	Limits     capabilitiesLimits `json:"limits"`
}

func (s *Server) capabilities(w http.ResponseWriter, _ *http.Request) {
	out := capabilitiesResp{
		APIVersion: "v1",
		SSETypes:   []string{sseTypeEnv},
		Limits: capabilitiesLimits{
			MaxBodyBytes:         maxRequestBodyBytes,
			EnvelopePageMaxCount: maxEnvelopePageLimit,
			EnvelopePageMaxBytes: envelopePageMaxBytes,
		},
	}
	if _, ok := s.store.(EnvelopeBatchStore); ok {
		out.BatchPush = true
		out.Limits.BatchMaxEnvelopes = s.batchMaxEnvelopes()
	}
	if _, ok := s.store.(notifyStore); ok {
		out.SSETypes = append(out.SSETypes, sseTypePresence)
	}
	out.Notify = notifyBackendOf(s.store)
	writeJSON(w, http.StatusOK, out)
}
