package relay

import "net/http"

// GET /v1/capabilities tells a client which optional features this relay
// serves, so it can use them without probing routes for a 404. Like
// /v1/health it needs no access token, and it is content-free: it describes
// the relay build and its configuration, never a workspace, tenant or caller.
//
//	{"apiVersion":"v1","sseTypes":["env"],"batchPush":true,"notify":"inprocess",
//	 "limits":{"maxBodyBytes":4194304,"envelopePageMaxCount":1000,
//	           "envelopePageMaxBytes":4194304,"batchMaxEnvelopes":100}}
//
//   - apiVersion: the route family ("v1").
//   - sseTypes: what GET /v1/workspaces/{id}/events delivers; "env" is the
//     envelope nudge, data: {"seq":N} on every new envelope.
//   - batchPush: POST /v1/workspaces/{id}/envelopes:batch is served.
//   - notify: how event streams learn of new envelopes: "inprocess" (only
//     appends made through this relay process wake its streams) or "none".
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
		SSETypes:   []string{"env"},
		Notify:     "none",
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
		out.Notify = "inprocess"
	}
	writeJSON(w, http.StatusOK, out)
}
