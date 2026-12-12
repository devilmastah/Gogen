package projectfile

import (
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"

	"gogen/internal/config"

	"gopkg.in/yaml.v3"
)

// Load reads and parses a project file from disk.
func Load(path string) (*ProjectFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(path, ".conf") {
		return ParseConfigFile(path, string(data))
	}
	return ParseContent(path, string(data))
}

// LoadFromWorkingDir discovers and loads project config and guidelines
// separately.  .conf files (pure YAML) take precedence over front-matter
// in .md files.  Guidelines come from whichever .md file has body content.
func LoadFromWorkingDir(workingDir string) (*ProjectFile, error) {
	pf := &ProjectFile{}

	// Load config: .conf first, then front matter from .md as fallback.
	cfgPath, cfgOK := DiscoverConfigPath(workingDir)
	if cfgOK {
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(cfgPath, ".conf") {
			cfg, err := parseYAMLConfig(string(data))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", cfgPath, err)
			}
			pf.Config = cfg
			pf.HasConfig = true
		} else {
			// .md with front matter or plain guidelines
			parsed, err := ParseContent(cfgPath, string(data))
			if err != nil {
				return nil, err
			}
			if parsed.HasConfig {
				pf.Config = parsed.Config
				pf.HasConfig = true
			}
			if parsed.Guidelines != "" {
				pf.Guidelines = parsed.Guidelines
				pf.Path = parsed.Path
			}
		}
	}

	// Load guidelines: separate .md file, falling back to body of config .md.
	gPath, gOK := DiscoverGuidelinesPath(workingDir)
	if gOK && (pf.Guidelines == "" || gPath != cfgPath) {
		data, err := os.ReadFile(gPath)
		if err != nil {
			return nil, err
		}
		body := string(data)
		if strings.HasPrefix(strings.TrimRight(body, "\n"), "---") {
			body = extractMarkdownBody(body)
		}
		body = strings.TrimSpace(body)
		if body != "" {
			pf.Guidelines = body
			pf.Path = gPath
		}
	}

	if !pf.HasConfig && pf.Guidelines == "" {
		return nil, nil
	}
	return pf, nil
}

// ParseConfigFile parses a pure-YAML .conf file (no front-matter delimiters).
func ParseConfigFile(path, content string) (*ProjectFile, error) {
	cfg, err := parseYAMLConfig(content)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &ProjectFile{Path: path, HasConfig: true, Config: cfg}, nil
}

// parseYAMLConfig unmarshals YAML into a FileConfig (shared by .conf and front matter).
func parseYAMLConfig(yamlText string) (FileConfig, error) {
	return parseYAMLFrontMatter(yamlText)
}

// ParseContent parses project file content (front matter + body).
func ParseContent(path, content string) (*ProjectFile, error) {
	pf := &ProjectFile{Path: path}
	yamlText, body, hasFM, err := splitFrontMatter(content)
	if err != nil {
		if errors.Is(err, errFrontMatterNoNewline) {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		// Unclosed front matter: findClosingDelimiter's error is returned
		// without the path prefix, matching the historical message.
		return nil, err
	}
	if !hasFM {
		pf.Guidelines = body
		return pf, nil
	}
	cfg, err := parseYAMLFrontMatter(yamlText)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	pf.HasConfig = true
	pf.Config = cfg
	pf.Guidelines = body
	return pf, nil
}

// errFrontMatterNoNewline is returned by splitFrontMatter when the opening
// --- is not followed by a newline. ParseContent wraps it with the file path
// to match the historical error message.
var errFrontMatterNoNewline = errors.New("front matter must start with --- on line 1 followed by a newline")

// splitFrontMatter splits content into YAML front matter (yamlText) and body.
// hasFM is false when the content has no front matter, in which case body is
// the whole content with trailing newlines stripped. err is non-nil when a
// front matter block is opened but malformed (missing newline after the
// opening ---, or no closing --- delimiter).
func splitFrontMatter(content string) (yamlText, body string, hasFM bool, err error) {
	trimmed := strings.TrimRight(content, "\n")
	if !strings.HasPrefix(trimmed, "---") {
		return "", trimmed, false, nil
	}
	rest := trimmed[3:]
	if strings.HasPrefix(rest, "\n") {
		rest = rest[1:]
	} else if strings.HasPrefix(rest, "\r\n") {
		rest = rest[2:]
	} else {
		return "", "", true, errFrontMatterNoNewline
	}

	closeAt, closeLen, err := findClosingDelimiter(rest)
	if err != nil {
		return "", "", true, err
	}
	return rest[:closeAt], strings.TrimLeft(rest[closeAt+closeLen:], "\n"), true, nil
}

func findClosingDelimiter(s string) (index int, length int, err error) {
	// Take the earliest delimiter, not the first pattern that matches: with
	// mixed line endings several patterns can be present and a later match of
	// an earlier-tried pattern must not win over an earlier one.
	best, bestLen := -1, 0
	for _, sep := range []string{"\n---\n", "\n---\r\n", "\r\n---\r\n", "\r\n---\n"} {
		if idx := strings.Index(s, sep); idx >= 0 && (best < 0 || idx < best) {
			best, bestLen = idx, len(sep)
		}
	}
	if best >= 0 {
		return best, bestLen, nil
	}
	if idx := strings.LastIndex(s, "\n---"); idx >= 0 && strings.TrimSpace(s[idx:]) == "---" {
		return idx, len(s) - idx, nil
	}
	return 0, 0, fmt.Errorf("front matter opened with --- but no closing --- delimiter found")
}

func parseYAMLFrontMatter(yamlText string) (FileConfig, error) {
	var cfg FileConfig
	if err := yaml.Unmarshal([]byte(yamlText), &cfg); err != nil {
		return FileConfig{}, fmt.Errorf("invalid YAML front matter: %w", err)
	}
	mode, err := normalizeContextManagement(cfg.ContextManagement)
	if err != nil {
		return FileConfig{}, err
	}
	cfg.ContextManagement = mode
	if cfg.ContextOverrides != nil {
		pins, err := config.NormalizeContextOverrides(*cfg.ContextOverrides)
		if err != nil {
			return FileConfig{}, err
		}
		cfg.ContextOverrides = &pins
	}
	if err := validateMCPServers(cfg.MCPServers); err != nil {
		return FileConfig{}, err
	}
	if _, ok := config.NormalizeProviderAPI(cfg.OpenAIAPI); !ok {
		return FileConfig{}, fmt.Errorf("openai_api: unknown api %q (want auto, chat-completions, responses, messages, or generate-content)", cfg.OpenAIAPI)
	}
	if err := validateOpenAIProviders(cfg.OpenAIProviders); err != nil {
		return FileConfig{}, err
	}
	cfg.applyLegacyKeyAliases()
	return cfg, nil
}

func normalizeContextManagement(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	switch mode {
	case "", config.ContextManagementAuto, config.ContextManagementCustom, config.ContextManagementManual:
		return mode, nil
	default:
		return "", fmt.Errorf("context_management: unknown mode %q (want auto, custom or manual)", raw)
	}
}

// applyLegacyKeyAliases maps pre-rename keys onto their current fields so
// existing project files keep working after a rename, with a deprecation
// warning instead of the setting being silently dropped (yaml.Unmarshal
// ignores unknown keys). The current key wins when both are present.
// Aliased values are cleared so they never leak into other paths (e.g. a
// --save-config regeneration, which renders a separate projection struct).
func (cfg *FileConfig) applyLegacyKeyAliases() {
	if cfg.KeepRecentMessages != nil {
		log.Printf("warning: keep_recent_messages is deprecated; use compact_keep_recent_messages instead")
		if cfg.CompactKeepRecentMessages == nil {
			cfg.CompactKeepRecentMessages = cfg.KeepRecentMessages
		}
		cfg.KeepRecentMessages = nil
	}
	if cfg.CommandTimeoutSecs != nil {
		log.Printf("warning: command_timeout_secs is deprecated; use command_idle_timeout_secs instead")
		// CommandIdleTimeoutSecs is a plain int (0 = use the default), so
		// "current key absent" means zero. An explicit legacy 0 is a no-op
		// either way.
		if cfg.CommandIdleTimeoutSecs == 0 {
			cfg.CommandIdleTimeoutSecs = *cfg.CommandTimeoutSecs
		}
		cfg.CommandTimeoutSecs = nil
	}
}

// validateMCPServers enforces the required fields on each MCP server entry.
// Typed YAML decoding handles structure and scalar types; this catches empty
// name/command values, which decode without error.
func validateMCPServers(servers []MCPServerEntry) error {
	for i, s := range servers {
		if s.Name == "" || s.Command == "" {
			return fmt.Errorf("mcp_servers[%d] requires name and command", i)
		}
	}
	return nil
}

// validateOpenAIProviders enforces the required fields on each provider
// entry. Typed YAML decoding handles structure and scalar types; this
// catches empty name values, which decode without error. An empty base URL
// is valid (the official OpenAI endpoint) and an empty API key is valid
// for local endpoints that need none.
func validateOpenAIProviders(providers []OpenAIProviderEntry) error {
	for i, p := range providers {
		if p.Name == "" {
			return fmt.Errorf("openai_providers[%d] requires name", i)
		}
		if _, ok := config.NormalizeProviderAPI(p.API); !ok {
			return fmt.Errorf("openai_providers[%d]: unknown api %q (want auto, chat-completions, responses, messages, or generate-content)", i, p.API)
		}
		for modelID, ov := range p.ModelOverrides {
			if strings.TrimSpace(modelID) == "" {
				return fmt.Errorf("openai_providers[%d]: model_overrides key must be a model ID", i)
			}
			if _, ok := config.NormalizeProviderAPI(ov.API); !ok {
				return fmt.Errorf("openai_providers[%d].model_overrides[%q]: unknown api %q", i, modelID, ov.API)
			}
			if ov.BaseURL != "" {
				u, err := url.Parse(strings.TrimSpace(ov.BaseURL))
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return fmt.Errorf("openai_providers[%d].model_overrides[%q]: invalid base_url %q (want http(s))", i, modelID, ov.BaseURL)
				}
			}
		}
	}
	return nil
}
