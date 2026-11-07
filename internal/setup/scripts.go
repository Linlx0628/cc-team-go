package setup

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Placeholder tokens used by the generated installer templates. The templates
// are the legacy generators' output with the member-specific parts swapped for
// these tokens; keeping the shell/JSON bodies verbatim means `$`, backticks and
// `\\n` reach the browser exactly as the Node implementation emitted them.
const (
	phKey       = "__CC_KEY__"
	phUsername  = "__CC_USERNAME__"
	phOrigin    = "__CC_ORIGIN__"
	phBase      = "__CC_BASE__"
	phEnvJSON   = "__CC_ENV_JSON__"
	phCatalog   = "__CC_CATALOG__"
	phTopBlock  = "__CC_TOP_BLOCK__"
	phProvBlock = "__CC_PROV_BLOCK__"
	phModelNote = "__CC_MODEL_NOTE__"
	phModelTail = "__CC_MODEL_TAIL__"
)

// BuildClaudeScript renders the POSIX sh installer for Claude Code, served as
// `curl … | sh` with the key, origin, username and entry path filled in.
func BuildClaudeScript(key, host, username, proto, basePath string) string {
	origin := origin(proto, host)
	base := origin + basePath
	return strings.NewReplacer(
		phKey, key,
		phUsername, username,
		phOrigin, origin,
		phBase, base,
		phEnvJSON, claudeEnvJSON(base, key),
	).Replace(claudeSHTemplate)
}

// BuildClaudeScriptWin renders the PowerShell installer for Claude Code.
func BuildClaudeScriptWin(key, host, username, proto, basePath string) string {
	origin := origin(proto, host)
	base := origin + basePath
	return strings.NewReplacer(
		phKey, key,
		phUsername, username,
		phOrigin, origin,
		phBase, base,
		phEnvJSON, claudeEnvJSON(base, key),
	).Replace(claudeWinTemplate)
}

// BuildCodexScript renders the POSIX sh installer for Codex with an empty model
// catalog, which is what a member whose plans declare no alias receives.
//
// basePath is accepted for signature symmetry with the Claude builders and is
// ignored: the legacy Codex installer always points the provider at
// <origin>/v1, because Codex appends the protocol path itself.
func BuildCodexScript(key, host, username, proto, basePath string) string {
	return BuildCodexScriptWithCatalog(key, host, username, proto, basePath, EmptyCodexCatalogJSON, "")
}

// BuildCodexScriptWin is the PowerShell counterpart of BuildCodexScript.
func BuildCodexScriptWin(key, host, username, proto, basePath string) string {
	return BuildCodexScriptWinWithCatalog(key, host, username, proto, basePath, EmptyCodexCatalogJSON, "")
}

// BuildCodexScriptWithCatalog renders the Codex installer with the member's
// models.json body and default model, matching the legacy
// buildCodexSetupScript(key, host, username, catalogJson, defaultModel, proto).
func BuildCodexScriptWithCatalog(key, host, username, proto, basePath, catalogJSON, defaultModel string) string {
	tail, note := codexModelDecorations(defaultModel, `echo`)
	return strings.NewReplacer(
		phUsername, username,
		phKey, key,
		phOrigin, origin(proto, host),
		phCatalog, catalogOrEmpty(catalogJSON),
		phTopBlock, codexTopKeysTOML(defaultModel, origin(proto, host)+"/v1"),
		phProvBlock, codexProviderTOML(origin(proto, host), key),
		phModelNote, note,
		phModelTail, tail,
	).Replace(codexSHTemplate)
}

// BuildCodexScriptWinWithCatalog is the PowerShell counterpart of
// BuildCodexScriptWithCatalog.
func BuildCodexScriptWinWithCatalog(key, host, username, proto, basePath, catalogJSON, defaultModel string) string {
	tail, note := codexModelDecorations(defaultModel, `Write-Host`)
	return strings.NewReplacer(
		phUsername, username,
		phKey, key,
		phOrigin, origin(proto, host),
		phCatalog, catalogOrEmpty(catalogJSON),
		phTopBlock, codexTopKeysTOML(defaultModel, origin(proto, host)+"/v1"),
		phProvBlock, codexProviderTOML(origin(proto, host), key),
		phModelNote, note,
		phModelTail, tail,
	).Replace(codexWinTemplate)
}

// codexModelDecorations renders the two default-model mentions that only appear
// when the catalog has a default model. echoCmd is the shell echo built-in used
// by the POSIX template or the PowerShell Write-Host cmdlet.
func codexModelDecorations(defaultModel, echoCmd string) (tail, note string) {
	if defaultModel == "" {
		return "\n", ""
	}
	note = "（默认模型 " + defaultModel + "）"
	tail = "\n" + echoCmd + " \"默认模型 " + defaultModel + "；模型选择器中可切换方案配置的其他别名。\"\n"
	return tail, note
}

// codexProviderTOML renders the [model_providers.ccteam] block Codex needs.
func codexProviderTOML(origin, key string) string {
	return "[model_providers.ccteam]\n" +
		"name = \"CC Team Gateway\"\n" +
		"base_url = \"" + origin + "/v1\"\n" +
		"wire_api = \"responses\"\n" +
		"requires_openai_auth = false\n" +
		"supports_websockets = false\n" +
		"experimental_bearer_token = \"" + key + "\""
}

// codexTopKeysTOML renders the top-level keys the installer merges into
// config.toml. openai_base_url carries remote-compaction traffic through the
// gateway as well, so those tokens are metered too.
func codexTopKeysTOML(defaultModel, baseURL string) string {
	var b strings.Builder
	b.WriteString("model_provider = \"ccteam\"\n")
	if defaultModel != "" {
		b.WriteString("model = \"" + defaultModel + "\"\n")
	}
	b.WriteString("model_catalog_json = \"~/.codex/models.json\"\n")
	b.WriteString("openai_base_url = \"" + baseURL + "\"")
	return b.String()
}

// claudeEnvJSON reproduces claudeEnvJson: JSON.stringify(..., null, 2) with the
// member's URL and key, byte-identical for the token-shaped values the gateway
// issues.
func claudeEnvJSON(base, key string) string {
	var doc struct {
		Env struct {
			BaseURL string `json:"ANTHROPIC_BASE_URL"`
			Token   string `json:"ANTHROPIC_AUTH_TOKEN"`
		} `json:"env"`
	}
	doc.Env.BaseURL = base
	doc.Env.Token = key
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(doc); err != nil {
		return ""
	}
	return strings.TrimRight(buf.String(), "\n")
}

func catalogOrEmpty(catalogJSON string) string {
	if strings.TrimSpace(catalogJSON) == "" {
		return EmptyCodexCatalogJSON
	}
	return catalogJSON
}

// scheme mirrors the legacy `proto || "http"`.
func scheme(proto string) string {
	if proto == "" {
		return "http"
	}
	return proto
}

// origin renders scheme://host, the gateway root the scripts talk to.
func origin(proto, host string) string {
	return scheme(proto) + "://" + host
}
