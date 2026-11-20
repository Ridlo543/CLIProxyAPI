package executor

import (
	"context"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxyusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// codexRequestedAlias resolves the client-visible model name for a Codex
// request. The router rewrites the payload model to the upstream target, so the
// alias has to come from request metadata (or the usage context) instead of the
// payload itself. A provider prefix such as "codex/" is stripped.
func codexRequestedAlias(ctx context.Context, opts cliproxyexecutor.Options) string {
	alias := helps.PayloadRequestedModel(opts, "")
	if strings.TrimSpace(alias) == "" {
		alias = cliproxyusage.RequestedModelAliasFromContext(ctx)
	}
	if _, after, ok := strings.Cut(alias, "/"); ok && after != "" {
		alias = after
	}
	return strings.TrimSpace(alias)
}

// applySystemInstructionDoc prepends the operator-configured Codex system
// instruction to the request instructions when the requested alias is listed in
// codex.system-instruction-models.
//
// Matching is exact and case-insensitive against the requested alias, never
// against the upstream model: a fork alias and its canonical model resolve to
// the same upstream name, so substring or upstream matching would leak the
// persona into every sibling Codex model.
func (e *CodexExecutor) applySystemInstructionDoc(ctx context.Context, opts cliproxyexecutor.Options, doc *ojson.Doc) bool {
	if e == nil || e.cfg == nil || doc == nil {
		return false
	}
	instruction := strings.TrimSpace(e.cfg.Codex.SystemInstruction)
	if instruction == "" || len(e.cfg.Codex.SystemInstructionModels) == 0 {
		return false
	}
	if !codexModelMatchesSystemInstruction(codexRequestedAlias(ctx, opts), e.cfg.Codex.SystemInstructionModels) {
		return false
	}

	// Operator text goes first so it takes precedence over whatever the client
	// already sent; the client instruction is preserved verbatim after it.
	existing := strings.TrimSpace(doc.Get("instructions").String())
	if existing == "" {
		return doc.Set("instructions", instruction) == nil
	}
	return doc.Set("instructions", instruction+"\n\n"+existing) == nil
}

// codexModelMatchesSystemInstruction reports whether modelName exactly equals
// one of the configured patterns, ignoring case and surrounding whitespace.
func codexModelMatchesSystemInstruction(modelName string, patterns []string) bool {
	needle := strings.ToLower(strings.TrimSpace(modelName))
	if needle == "" {
		return false
	}
	for _, pattern := range patterns {
		if strings.ToLower(strings.TrimSpace(pattern)) == needle {
			return true
		}
	}
	return false
}