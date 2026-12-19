package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// MCP revision 2026-07-28 is the modern, stateless protocol era. Earlier
// revisions continue to use the initialize handshake implemented below.
const mcpModernProtocol = "2026-07-28"

const (
	mcpProtocolVersionMetaKey = "io.modelcontextprotocol/protocolVersion"
	mcpClientCapabilitiesKey  = "io.modelcontextprotocol/clientCapabilities"
	mcpServerInfoMetaKey      = "io.modelcontextprotocol/serverInfo"
	mcpErrHeaderMismatch      = -32020
	mcpErrUnsupportedProtocol = -32022
)

// mcpSupportedProtocolVersions is ordered with the newest revision first.
// Keep this list deterministic: it is returned to clients and in error data.
var mcpSupportedProtocolVersions = []string{
	mcpModernProtocol,
	"2025-11-25",
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

func mcpSupportedVersions() []string {
	return append([]string(nil), mcpSupportedProtocolVersions...)
}

// mcpProtocolVersionShape is the strict YYYY-MM-DD shape every MCP protocol
// revision has: exactly four digits, a dash, two digits, a dash, two digits.
var mcpProtocolVersionShape = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// mcpIsModernProtocolVersion reports whether version belongs to the stateless
// era. Protocol revisions are date strings, so their lexical order is their
// chronological order — but only for well-formed dates. A header or envelope
// value such as "banana" or "2026-7-28" compares >= "2026-07-28" lexically and
// would otherwise flip a legacy request into the modern era by accident, so
// anything that is not a strict, real YYYY-MM-DD date is legacy.
func mcpIsModernProtocolVersion(version string) bool {
	if !mcpProtocolVersionShape.MatchString(version) {
		return false
	}
	if _, err := time.Parse("2006-01-02", version); err != nil {
		return false
	}
	return version >= mcpModernProtocol
}

// mcpDiscoverResult returns the 2026-07-28 discovery result. In particular,
// serverInfo belongs in result metadata, not in the legacy initialize result's
// top-level serverInfo field.
func mcpDiscoverResult(serverName string) (json.RawMessage, *mcpError) {
	base, err := json.Marshal(map[string]any{
		"supportedVersions": mcpSupportedVersions(),
		"capabilities":      map[string]any{"tools": map[string]any{}},
	})
	if err != nil {
		return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The discovery result could not be encoded."}
	}
	return mcpModernResult(base, serverName, true)
}

// mcpModernResult adds the fields required on every 2026-07-28 result. The
// cache hints are required for discovery and list results; tools/call is not a
// cacheable result and deliberately does not get them.
func mcpModernResult(result json.RawMessage, serverName string, cacheable bool) (json.RawMessage, *mcpError) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(result, &fields); err != nil || fields == nil {
		return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The MCP result could not be encoded."}
	}
	fields["resultType"] = json.RawMessage(`"complete"`)

	meta := map[string]json.RawMessage{}
	if raw, ok := fields["_meta"]; ok {
		if err := json.Unmarshal(raw, &meta); err != nil || meta == nil {
			return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The MCP result metadata could not be encoded."}
		}
	}
	serverInfo, err := json.Marshal(map[string]any{"name": serverName, "version": "1"})
	if err != nil {
		return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The MCP server identity could not be encoded."}
	}
	meta[mcpServerInfoMetaKey] = serverInfo
	fields["_meta"], err = json.Marshal(meta)
	if err != nil {
		return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The MCP result metadata could not be encoded."}
	}
	if cacheable {
		fields["ttlMs"] = json.RawMessage("0")
		fields["cacheScope"] = json.RawMessage(`"private"`)
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The MCP result could not be encoded."}
	}
	return encoded, nil
}

// mcpValidateRequest validates the modern per-request envelope and its
// Streamable HTTP mirrors. Requests without the reserved protocol-version
// metadata remain legacy requests, even when an older SDK sends the legacy
// MCP-Protocol-Version header after initialize.
func mcpValidateRequest(r *http.Request, msg *mcpIn) *mcpError {
	msg.modern = false
	if msg.Method == "" {
		return nil
	}

	var params struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	paramsErr := json.Unmarshal(msg.Params, &params)
	headerVersion := r.Header.Get("MCP-Protocol-Version")
	modernHeader := mcpIsModernProtocolVersion(headerVersion)

	var version string
	hasVersion := false
	if paramsErr == nil {
		if raw, ok := params.Meta[mcpProtocolVersionMetaKey]; ok {
			hasVersion = true
			if err := json.Unmarshal(raw, &version); err != nil || version == "" {
				msg.modern = true
				return mcpInvalidModernRequest("Invalid _meta envelope: protocol version must be a non-empty string.")
			}
		}
	}
	modern := hasVersion || modernHeader
	if !modern {
		// A malformed legacy params value is left to the method's existing
		// validation.
		return nil
	}
	msg.modern = true
	if paramsErr != nil || !hasVersion {
		return mcpInvalidModernRequest("Invalid params: the modern request is missing the required per-request _meta envelope.")
	}
	if version != mcpModernProtocol {
		return &mcpError{
			Code:    mcpErrUnsupportedProtocol,
			Message: "Unsupported protocol version",
			Data: map[string]any{
				"supported": mcpSupportedVersions(),
				"requested": version,
			},
			Status: http.StatusBadRequest,
		}
	}
	methodHeader := r.Header.Get("Mcp-Method")
	if headerVersion != "" && headerVersion != version {
		return mcpHeaderMismatch("MCP-Protocol-Version header does not match the request protocol version.")
	}
	if methodHeader != "" && methodHeader != msg.Method {
		return mcpHeaderMismatch("Mcp-Method header does not match the request method.")
	}
	// The 2026 transport leaves notification header presence undefined. The
	// official SDK therefore permits an enveloped notification without these
	// mirrors; requests (messages with an id) must carry them.
	if msg.ID != nil {
		if headerVersion == "" {
			return mcpHeaderMismatch("The MCP-Protocol-Version header is required for a modern request.")
		}
		if methodHeader == "" {
			return mcpHeaderMismatch("The Mcp-Method header is required for a modern request.")
		}
	}

	if raw, ok := params.Meta[mcpClientCapabilitiesKey]; !ok {
		return mcpInvalidModernRequest("The modern request must carry _meta.io.modelcontextprotocol/clientCapabilities.")
	} else {
		var capabilities map[string]any
		if err := json.Unmarshal(raw, &capabilities); err != nil || capabilities == nil {
			return mcpInvalidModernRequest("The modern request clientCapabilities metadata must be an object.")
		}
	}

	if msg.ID != nil && msg.Method == "tools/call" {
		var call struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(msg.Params, &call); err != nil || call.Name == "" {
			return mcpHeaderMismatch("The Mcp-Name header requires a non-empty tools/call params.name.")
		}
		headerName := r.Header.Get("Mcp-Name")
		if headerName == "" {
			return mcpHeaderMismatch("The Mcp-Name header is required for tools/call.")
		}
		decoded, err := mcpDecodeHeaderValue(headerName)
		if err != nil || decoded != call.Name {
			return mcpHeaderMismatch("Mcp-Name header does not match the requested tool.")
		}
	}
	return nil
}

func mcpInvalidModernRequest(message string) *mcpError {
	return &mcpError{Code: mcpErrInvalidParams, Message: message, Status: http.StatusBadRequest}
}

func mcpHeaderMismatch(message string) *mcpError {
	return &mcpError{Code: mcpErrHeaderMismatch, Message: message, Status: http.StatusBadRequest}
}

// mcpDecodeHeaderValue decodes the base64 sentinel used by Mcp-Name and
// Mcp-Param-* headers when a value is not safe as a plain ASCII header value.
func mcpDecodeHeaderValue(value string) (string, error) {
	const prefix = "=?base64?"
	const suffix = "?="
	hasPrefix := strings.HasPrefix(value, prefix)
	hasSuffix := strings.HasSuffix(value, suffix)
	if !hasPrefix && !hasSuffix {
		return value, nil
	}
	if !hasPrefix || !hasSuffix || len(value) <= len(prefix)+len(suffix) {
		return "", fmt.Errorf("malformed base64 header sentinel")
	}
	encoded := strings.TrimSuffix(strings.TrimPrefix(value, prefix), suffix)
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}
