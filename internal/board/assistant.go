package board

import (
	"html/template"
	"strings"
)

// DefaultAssistant is ASSISTANT_NAME's default.
const DefaultAssistant = "Claude"

// Assistant is what pages, messages and the chat call the assistant
// (ASSISTANT_NAME); "" is DefaultAssistant.
type Assistant string

// Name is the assistant's name: "Chat with <Name>".
func (a Assistant) Name() string {
	if s := strings.TrimSpace(string(a)); s != "" {
		return s
	}
	return DefaultAssistant
}

// Default reports whether pages read as they always have.
func (a Assistant) Default() bool { return a.Name() == DefaultAssistant }

// Agent names what builds the asks: "an unattended <Agent> agent".
func (a Assistant) Agent() string {
	if a.Default() {
		return "Claude Code"
	}
	return a.Name()
}

// ModelValue is a model ID as a form value; a renamed assistant's forms
// leave out the vendor prefix, which FullModel puts back.
func (a Assistant) ModelValue(id string) string {
	if a.Default() {
		return id
	}
	return strings.TrimPrefix(id, modelPrefix)
}

const modelPrefix = "claude-"

// FullModel is the model ID for a form value from ModelValue.
func FullModel(v string) string {
	if v == "" || strings.HasPrefix(v, modelPrefix) {
		return v
	}
	return modelPrefix + v
}

// Funcs are the templates' assistant, agent, assistantDefault and modelValue.
func (a Assistant) Funcs() template.FuncMap {
	return template.FuncMap{
		"assistant":        a.Name,
		"agent":            a.Agent,
		"assistantDefault": a.Default,
		"modelValue":       a.ModelValue,
	}
}
