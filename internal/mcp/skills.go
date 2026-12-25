package mcp

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

const (
	SkillsExtensionID  = "io.modelcontextprotocol/skills"
	skillsTTLMs        = 3_600_000 // 1 hour
	skillsCacheScope   = "public"
	skillURIPrefix     = "skill://"
	markdownMimeType   = "text/markdown"
	resourceNotFoundRC = -32002
)

//go:embed skills/steamcp-discovery/SKILL.md skills/steamcp-discovery/references/*.md
var embeddedSkillsFS embed.FS

// SkillResourceManifest describes one file in a SEP-2640 skill manifest.
type SkillResourceManifest struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}

// SkillEntry matches the SEP-2640 skills/list item and skills/get response shape.
type SkillEntry struct {
	URI         string                  `json:"uri"`
	Frontmatter map[string]any          `json:"frontmatter"`
	Resources   []SkillResourceManifest `json:"resources"`
}

// ResourceDescriptor describes a file exposed via MCP resources/list.
type ResourceDescriptor struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	Size        int    `json:"size,omitempty"`
}

type embeddedResource struct {
	Descriptor ResourceDescriptor
	Digest     string
	Text       string
}

var (
	canonicalSkills           []SkillEntry
	skillByURI                map[string]SkillEntry
	resourceByURI             map[string]embeddedResource
	cachedSkillsListResult    json.RawMessage
	cachedResourcesListResult json.RawMessage
)

func init() {
	skillByURI = make(map[string]SkillEntry)
	resourceByURI = make(map[string]embeddedResource)

	entries, err := fs.ReadDir(embeddedSkillsFS, "skills")
	if err != nil {
		panic("failed to read embedded MCP skills directory: " + err.Error())
	}

	var allResources []ResourceDescriptor

	for _, dir := range entries {
		if !dir.IsDir() {
			continue
		}
		slug := dir.Name()
		skillRoot := path.Join("skills", slug)
		skillMDPath := path.Join(skillRoot, "SKILL.md")

		rawSkillMD, err := embeddedSkillsFS.ReadFile(skillMDPath)
		if err != nil {
			panic(fmt.Sprintf("embedded skill %q missing SKILL.md: %v", slug, err))
		}
		fm, err := parseSkillFrontmatter(string(rawSkillMD))
		if err != nil {
			panic(fmt.Sprintf("embedded skill %q invalid frontmatter: %v", slug, err))
		}

		skillURI := skillURIPrefix + slug + "/SKILL.md"
		var manifest []SkillResourceManifest

		err = fs.WalkDir(embeddedSkillsFS, skillRoot, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			raw, readErr := embeddedSkillsFS.ReadFile(p)
			if readErr != nil {
				return readErr
			}
			rel := strings.TrimPrefix(p, skillRoot+"/")
			uri := skillURIPrefix + slug + "/" + rel
			sum := sha256.Sum256(raw)
			digest := "sha256:" + hex.EncodeToString(sum[:])

			desc := fmt.Sprintf("Supporting reference for %s skill (%s).", slug, rel)
			if rel == "SKILL.md" {
				if dStr, ok := fm["description"].(string); ok && dStr != "" {
					desc = dStr
				}
			}

			rd := ResourceDescriptor{
				URI:         uri,
				Name:        slug + "/" + rel,
				Description: desc,
				MimeType:    markdownMimeType,
				Size:        len(raw),
			}
			resourceByURI[uri] = embeddedResource{
				Descriptor: rd,
				Digest:     digest,
				Text:       string(raw),
			}
			allResources = append(allResources, rd)
			manifest = append(manifest, SkillResourceManifest{
				URI:    uri,
				Digest: digest,
				Size:   len(raw),
			})
			return nil
		})
		if err != nil {
			panic(fmt.Sprintf("failed to walk embedded skill %q: %v", slug, err))
		}

		sort.Slice(manifest, func(i, j int) bool { return manifest[i].URI < manifest[j].URI })
		entry := SkillEntry{
			URI:         skillURI,
			Frontmatter: fm,
			Resources:   manifest,
		}
		canonicalSkills = append(canonicalSkills, entry)
		skillByURI[skillURI] = entry
	}

	sort.Slice(canonicalSkills, func(i, j int) bool { return canonicalSkills[i].URI < canonicalSkills[j].URI })
	sort.Slice(allResources, func(i, j int) bool { return allResources[i].URI < allResources[j].URI })

	skillsPayload, err := json.Marshal(map[string]any{
		"skills":     canonicalSkills,
		"ttlMs":      skillsTTLMs,
		"cacheScope": skillsCacheScope,
	})
	if err != nil {
		panic("failed to pre-marshal skills/list payload: " + err.Error())
	}
	cachedSkillsListResult = skillsPayload

	resourcesPayload, err := json.Marshal(map[string]any{
		"resources": allResources,
	})
	if err != nil {
		panic("failed to pre-marshal resources/list payload: " + err.Error())
	}
	cachedResourcesListResult = resourcesPayload
}

// SkillEntries returns a copy of the registered SEP-2640 skills for discovery docs.
func SkillEntries() []SkillEntry {
	out := make([]SkillEntry, len(canonicalSkills))
	copy(out, canonicalSkills)
	return out
}

// parseSkillFrontmatter extracts simple top-level YAML frontmatter key/value pairs from SKILL.md.
func parseSkillFrontmatter(content string) (map[string]any, error) {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return nil, fmt.Errorf("missing opening YAML frontmatter delimiter")
	}
	rest := norm[len("---\n"):]
	endIdx := strings.Index(rest, "\n---\n")
	if endIdx < 0 {
		return nil, fmt.Errorf("missing closing YAML frontmatter delimiter")
	}
	block := rest[:endIdx]
	fm := make(map[string]any)
	for _, rawLine := range strings.Split(block, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			return nil, fmt.Errorf("malformed frontmatter line: %q", line)
		}
		k := strings.TrimSpace(line[:colon])
		v := strings.TrimSpace(line[colon+1:])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		fm[k] = v
	}
	name, _ := fm["name"].(string)
	desc, _ := fm["description"].(string)
	if name == "" || desc == "" {
		return nil, fmt.Errorf("frontmatter must include non-empty name and description")
	}
	return fm, nil
}

func handleSkillsGet(rawParams json.RawMessage) (any, *rpcError) {
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(rawParams, &p); err != nil || strings.TrimSpace(p.URI) == "" {
		return nil, &rpcError{Code: -32602, Message: "Invalid skills/get params: uri is required"}
	}
	entry, ok := skillByURI[strings.TrimSpace(p.URI)]
	if !ok {
		return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("Unknown skill URI: %s", truncateLabel(p.URI, maxReflectedNameRunes))}
	}
	return map[string]any{
		"uri":         entry.URI,
		"frontmatter": entry.Frontmatter,
		"resources":   entry.Resources,
		"ttlMs":       skillsTTLMs,
		"cacheScope":  skillsCacheScope,
	}, nil
}

func handleResourcesRead(rawParams json.RawMessage) (any, *rpcError) {
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(rawParams, &p); err != nil || strings.TrimSpace(p.URI) == "" {
		return nil, &rpcError{Code: -32602, Message: "Invalid resources/read params: uri is required"}
	}
	res, ok := resourceByURI[strings.TrimSpace(p.URI)]
	if !ok {
		return nil, &rpcError{Code: resourceNotFoundRC, Message: fmt.Sprintf("Resource not found: %s", truncateLabel(p.URI, maxReflectedNameRunes))}
	}
	return map[string]any{
		"contents": []map[string]any{
			{
				"uri":      res.Descriptor.URI,
				"mimeType": res.Descriptor.MimeType,
				"text":     res.Text,
			},
		},
	}, nil
}
