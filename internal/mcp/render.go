package mcp

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/shaul/mesh/internal/agentapi"
)

const maxRenderedTextBytes = 64 << 10

var nextActionHints = map[agentapi.Code]string{
	agentapi.HostUnreachable:          "Check that the host is online or run mesh wake HOST.",
	agentapi.HostIdentityMismatch:     "Verify the host identity and re-enroll before retrying.",
	agentapi.HostAuthenticationFailed: "Check device approval on the target host.",
	agentapi.AccessDenied:             "Check device approval and application identity on the target host.",
	agentapi.ProtocolUnsupported:      "Check host capabilities with mesh_hosts and update the target daemon.",
	agentapi.RequestOutcomeUnknown:    "mesh_run keeps no receipt, so the command may or may not have run; check its effects before retrying.",
	agentapi.ContextNotFound:          "Verify the context handle and active --identity, or run mesh context ls.",
	agentapi.ContextClosed:            "Open a new context with mesh context open.",
	agentapi.ResourceLimit:            "Too many concurrent runs for this host; wait for one to finish.",
}

func renderOutcomeText(envelope agentapi.Envelope, isError bool) string {
	var b strings.Builder
	if isError {
		renderErrors(&b, envelope.Errors)
		return truncateText(strings.TrimSpace(b.String()))
	}
	renderSuccessData(&b, envelope.Data)
	if len(envelope.Errors) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\nDiagnostics:\n")
		}
		renderErrors(&b, envelope.Errors)
	}
	if b.Len() == 0 {
		fmt.Fprintf(&b, "%s: %s", envelope.Operation, envelope.Status)
	}
	return truncateText(strings.TrimSpace(b.String()))
}

func renderErrors(b *strings.Builder, errs []agentapi.Error) {
	for i, item := range errs {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(b, "[%s] %s", item.Code, escapeControlText(item.Message))
		if hint := nextActionHints[item.Code]; hint != "" && (item.Code != agentapi.ResourceLimit || item.Operation == RunOperation) {
			b.WriteString(" Next: " + hint)
		}
	}
}

func renderSuccessData(b *strings.Builder, data any) {
	switch v := data.(type) {
	case agentapi.HostsData:
		renderHostsData(b, v)
	case agentapi.SessionPage:
		renderSessionPage(b, v)
	case RunResultData:
		renderRunResult(b, v)
	case JobListData:
		renderJobList(b, v)
	}
}

func renderHostsData(b *strings.Builder, data agentapi.HostsData) {
	fmt.Fprintf(b, "hosts: %d", len(data.Hosts))
	for _, host := range data.Hosts {
		label := hostLabel(host)
		fmt.Fprintf(b, "\n- %s (%s)", escapeControlText(label), host.Reachability)
		if host.Observed != nil && host.Observed.Daemon != "" {
			fmt.Fprintf(b, " daemon=%s", host.Observed.Daemon)
		}
	}
}

func hostLabel(host agentapi.HostSummary) string {
	if host.MachineName != "" {
		return host.MachineName
	}
	if host.HostID != nil && *host.HostID != "" {
		return *host.HostID
	}
	return "local"
}

func renderSessionPage(b *strings.Builder, data agentapi.SessionPage) {
	fmt.Fprintf(b, "sessions on %s (%s): %d", data.HostID, data.Freshness, len(data.Sessions))
	for _, row := range data.Sessions {
		fmt.Fprintf(b, "\n- %s %s", row.ID, row.State)
		if row.Label != "" {
			fmt.Fprintf(b, " %q", escapeControlText(row.Label))
		}
		if row.Cwd != "" {
			fmt.Fprintf(b, " cwd=%s", escapeControlText(row.Cwd))
		}
	}
	if data.NextPage != nil && *data.NextPage != "" {
		fmt.Fprintf(b, "\nnextPage: %s", *data.NextPage)
	}
}

func renderRunResult(b *strings.Builder, data RunResultData) {
	fmt.Fprintf(b, "run: %s", data.State)
	renderTermination(b, data.Termination)
	fmt.Fprintf(b, " (%d ms)", data.DurationMS)
	renderRunStream(b, "stdout", data.Stdout)
	renderRunStream(b, "stderr", data.Stderr)
}

func renderTermination(b *strings.Builder, t agentapi.ExecutionTermination) {
	if t.Kind == "" {
		return
	}
	fmt.Fprintf(b, " (%s", t.Kind)
	if t.Code != nil {
		fmt.Fprintf(b, " code=%d", *t.Code)
	}
	if t.Signal != nil {
		fmt.Fprintf(b, " signal=%d", *t.Signal)
	}
	if t.Reason != "" {
		fmt.Fprintf(b, " %s", escapeControlText(t.Reason))
	}
	b.WriteByte(')')
}

func renderRunStream(b *strings.Builder, name string, s RunStreamData) {
	if s.Data == "" && !s.Truncated && s.CloseReason == "eof" {
		return
	}
	fmt.Fprintf(b, "\n%s (%d bytes", name, s.TotalBytes)
	if s.Truncated {
		b.WriteString(", truncated")
	}
	if s.CloseReason != "" && s.CloseReason != "eof" {
		b.WriteString(", " + s.CloseReason)
	}
	b.WriteString("):\n")
	if s.Encoding == encodingUTF8 {
		b.WriteString(escapeControlText(s.Data))
		return
	}
	b.WriteString(s.Data)
}

func renderJobList(b *strings.Builder, data JobListData) {
	fmt.Fprintf(b, "jobs on %s: %d", data.HostID, len(data.Jobs))
	for _, item := range data.Jobs {
		fmt.Fprintf(b, "\n- %s (%s)", item.Job, item.State)
		if item.ExitCode != nil {
			fmt.Fprintf(b, " exit=%d", *item.ExitCode)
		}
		if item.Cwd != "" {
			fmt.Fprintf(b, " cwd=%s", escapeControlText(item.Cwd))
		}
	}
	if data.NextPage != nil && *data.NextPage != "" {
		fmt.Fprintf(b, "\nnextPage: %s", *data.NextPage)
	}
}

func escapeControlText(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		writeEscapedRune(&b, r)
	}
	return b.String()
}

func writeEscapedRune(b *strings.Builder, r rune) {
	if r == '\n' || r == '\t' {
		b.WriteRune(r)
		return
	}
	if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
		fmt.Fprintf(b, "\\u%04x", r)
		return
	}
	b.WriteRune(r)
}

func truncateText(text string) string {
	if len(text) <= maxRenderedTextBytes {
		return text
	}
	const suffix = "\n... (truncated)"
	limit := maxRenderedTextBytes - len(suffix)
	for limit > 0 && (text[limit]&0xc0) == 0x80 {
		limit--
	}
	return text[:limit] + suffix
}
