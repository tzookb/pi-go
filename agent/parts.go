package agent

import (
	"encoding/json"

	"github.com/zendev-sh/goai/provider"
)

// Parts is a content list. It is a plain []provider.Part with a stable JSON form (lowercase,
// omitempty), used by --mode json and the extension process protocol:
//
//	{"type":"text","text":"..."}
//	{"type":"tool-call","toolCallId":"...","toolName":"...","toolInput":{...}}
type Parts []provider.Part

type wirePart struct {
	Type            provider.PartType       `json:"type"`
	Text            string                  `json:"text,omitempty"`
	URL             string                  `json:"url,omitempty"`
	ToolCallID      string                  `json:"toolCallId,omitempty"`
	ToolName        string                  `json:"toolName,omitempty"`
	ToolInput       json.RawMessage         `json:"toolInput,omitempty"`
	ToolOutput      string                  `json:"toolOutput,omitempty"`
	CacheControl    string                  `json:"cacheControl,omitempty"`
	CacheControlTTL string                  `json:"cacheControlTtl,omitempty"`
	Detail          string                  `json:"detail,omitempty"`
	MediaType       string                  `json:"mediaType,omitempty"`
	Filename        string                  `json:"filename,omitempty"`
	RemoteRef       *provider.RemoteFileRef `json:"remoteRef,omitempty"`
	ProviderOptions map[string]any          `json:"providerOptions,omitempty"`
}

// MarshalJSON implements json.Marshaler.
func (ps Parts) MarshalJSON() ([]byte, error) {
	out := make([]wirePart, len(ps))
	for i, p := range ps {
		out[i] = wirePart{p.Type, p.Text, p.URL, p.ToolCallID, p.ToolName, p.ToolInput, p.ToolOutput,
			p.CacheControl, p.CacheControlTTL, p.Detail, p.MediaType, p.Filename, p.RemoteRef, p.ProviderOptions}
	}
	return json.Marshal(out)
}

// UnmarshalJSON implements json.Unmarshaler.
func (ps *Parts) UnmarshalJSON(b []byte) error {
	var in []wirePart
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	out := make(Parts, len(in))
	for i, w := range in {
		out[i] = provider.Part{Type: w.Type, Text: w.Text, URL: w.URL, ToolCallID: w.ToolCallID, ToolName: w.ToolName,
			ToolInput: w.ToolInput, ToolOutput: w.ToolOutput, CacheControl: w.CacheControl, CacheControlTTL: w.CacheControlTTL,
			Detail: w.Detail, MediaType: w.MediaType, Filename: w.Filename, RemoteRef: w.RemoteRef, ProviderOptions: w.ProviderOptions}
	}
	*ps = out
	return nil
}
