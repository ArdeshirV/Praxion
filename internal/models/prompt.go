package models

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
)

// PromptComponent is one reusable piece of prompt content. Stable components
// are intended to stay identical across equivalent requests so provider-side
// prefix caching can reuse them; dynamic content carries the current task.
type PromptComponent struct {
	ID      string `json:"id"`
	Content string `json:"content"`
}

// PromptPlan is a deterministic compilation of a prompt into a stable prefix
// and dynamic suffix. It is local reuse/structure only; provider-side cache
// hits are whatever the provider reports in usage.
type PromptPlan struct {
	Stable             []PromptComponent `json:"stable"`
	Dynamic            string            `json:"dynamic"`
	StableText         string            `json:"-"`
	Full               string            `json:"-"`
	StableHash         string            `json:"stable_hash"`
	StableTokensApprox int               `json:"stable_tokens_approx"`
	DuplicatesRemoved  int               `json:"duplicates_removed"`
}

// HashPromptContent returns a short deterministic content hash.
func HashPromptContent(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:16]
}

// CompilePrompt orders stable components deterministically by ID, removes
// duplicate content (keeping the lowest ID), and appends the dynamic text.
// The same stable components always produce the same stable prefix/hash even
// when the dynamic content changes.
func CompilePrompt(stable []PromptComponent, dynamic string) PromptPlan {
	cleaned := make([]PromptComponent, 0, len(stable))
	for _, c := range stable {
		c.ID = strings.TrimSpace(c.ID)
		if c.ID == "" || strings.TrimSpace(c.Content) == "" {
			continue
		}
		cleaned = append(cleaned, c)
	}
	sort.SliceStable(cleaned, func(i, j int) bool { return cleaned[i].ID < cleaned[j].ID })
	seen := map[string]bool{}
	dedup := make([]PromptComponent, 0, len(cleaned))
	removed := 0
	for _, c := range cleaned {
		k := HashPromptContent(c.Content)
		if seen[k] {
			removed++
			continue
		}
		seen[k] = true
		dedup = append(dedup, c)
	}
	var sb strings.Builder
	for i, c := range dedup {
		if i > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(c.Content)
	}
	stableText := sb.String()
	full := stableText
	if dynamic != "" {
		if full != "" {
			full += "\n\n"
		}
		full += dynamic
	}
	return PromptPlan{
		Stable:             dedup,
		Dynamic:            dynamic,
		StableText:         stableText,
		Full:               full,
		StableHash:         HashPromptContent(stableText),
		StableTokensApprox: len(stableText) / 4,
		DuplicatesRemoved:  removed,
	}
}

// ProviderCacheMode normalizes the provider prompt_cache setting.
func ProviderCacheMode(provider Provider) string {
	switch strings.ToLower(strings.TrimSpace(provider.PromptCache)) {
	case "anthropic", "openai":
		return strings.ToLower(strings.TrimSpace(provider.PromptCache))
	}
	return ""
}
