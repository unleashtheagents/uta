package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// PromptArgument describes an input parameter to a Prompt.
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// Prompt describes one prompt template advertised via prompts/list.
type Prompt struct {
	Name        string           `json:"name"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

// PromptMessage is a single message in a rendered PromptResult.
type PromptMessage struct {
	Role    string  `json:"role"`
	Content Content `json:"content"`
}

// PromptResult is the response payload of prompts/get.
type PromptResult struct {
	Description string          `json:"description,omitempty"`
	Messages    []PromptMessage `json:"messages"`
}

// PromptHandler renders a registered Prompt for the supplied arguments.
type PromptHandler func(ctx context.Context, args map[string]string) (PromptResult, error)

// PromptListFunc dynamically discovers prompts (e.g. workspace .steer files
// and MissionProfiles) on prompts/list.
type PromptListFunc func(ctx context.Context) ([]Prompt, error)

// PromptGetFunc resolves a dynamic prompt by name. Returning matched=false
// indicates the name was not recognized.
type PromptGetFunc func(ctx context.Context, name string, args map[string]string) (PromptResult, bool, error)

// RegisterPrompt registers a static prompt and its handler.
func (s *Server) RegisterPrompt(p Prompt, h PromptHandler) error {
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("prompt name is required")
	}
	if h == nil {
		return errors.New("prompt handler is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	replaced := false
	for i := range s.prompts {
		if s.prompts[i].Name == p.Name {
			s.prompts[i] = p
			replaced = true
			break
		}
	}
	if !replaced {
		s.prompts = append(s.prompts, p)
	}
	s.promptHandlers[p.Name] = h
	return nil
}

// SetPromptProvider installs dynamic prompt discovery callbacks used alongside
// any statically registered prompts.
func (s *Server) SetPromptProvider(listFn PromptListFunc, getFn PromptGetFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.promptListFn = listFn
	s.promptGetFn = getFn
}

// PromptCount returns the number of statically registered prompts.
func (s *Server) PromptCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.prompts)
}

func (s *Server) promptsListResponse(ctx context.Context, id json.RawMessage) *Message {
	s.mu.RLock()
	list := make([]Prompt, len(s.prompts))
	copy(list, s.prompts)
	listFn := s.promptListFn
	s.mu.RUnlock()

	if listFn != nil {
		dyn, err := listFn(ctx)
		if err != nil {
			return errorResponse(id, CodeInternalError, "prompts/list: "+err.Error())
		}
		seen := make(map[string]bool, len(list))
		for _, p := range list {
			seen[p.Name] = true
		}
		for _, p := range dyn {
			if !seen[p.Name] {
				seen[p.Name] = true
				list = append(list, p)
			}
		}
	}
	if list == nil {
		list = []Prompt{}
	}
	type body struct {
		Prompts []Prompt `json:"prompts"`
	}
	b, err := json.Marshal(body{Prompts: list})
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal prompts list: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

type promptGetParams struct {
	Name      string            `json:"name"`
	Arguments map[string]string `json:"arguments,omitempty"`
}

func (s *Server) promptsGetResponse(ctx context.Context, id, paramsRaw json.RawMessage) (resp *Message) {
	var p promptGetParams
	if err := json.Unmarshal(paramsRaw, &p); err != nil {
		return errorResponse(id, CodeInvalidParams, "prompts/get: "+err.Error())
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return errorResponse(id, CodeInvalidParams, "prompts/get: name is required")
	}

	defer func() {
		if r := recover(); r != nil {
			resp = errorResponse(id, CodeInternalError, fmt.Sprintf("prompt handler panicked: %v", r))
		}
	}()

	s.mu.RLock()
	handler, ok := s.promptHandlers[name]
	getFn := s.promptGetFn
	s.mu.RUnlock()

	args := p.Arguments
	if args == nil {
		args = map[string]string{}
	}

	var (
		res     PromptResult
		err     error
		matched bool
	)
	if ok {
		matched = true
		res, err = handler(ctx, args)
	} else if getFn != nil {
		res, matched, err = getFn(ctx, name, args)
	}

	if !matched {
		return errorResponse(id, CodeInvalidParams, "unknown prompt: "+name)
	}
	if err != nil {
		return errorResponse(id, CodeInvalidParams, "prompts/get: "+err.Error())
	}
	if res.Messages == nil {
		res.Messages = []PromptMessage{}
	}
	b, merr := json.Marshal(res)
	if merr != nil {
		return errorResponse(id, CodeInternalError, "marshal prompt result: "+merr.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}
