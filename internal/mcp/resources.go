package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrResourceNotFound signals that a requested resource URI does not exist.
var ErrResourceNotFound = errors.New("resource not found")

// Resource describes one concrete MCP resource advertised via resources/list.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// ResourceTemplate describes a parameterized URI pattern advertised via
// resources/templates/list.
type ResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// ResourceContents is one resolved item returned inside resources/read.
type ResourceContents struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// ResourceHandler resolves a concrete Resource URI.
type ResourceHandler func(ctx context.Context, uri string) ([]ResourceContents, error)

// ResourceTemplateHandler resolves a URI matching a ResourceTemplate.
type ResourceTemplateHandler func(ctx context.Context, uri string, params map[string]string) ([]ResourceContents, error)

// ResourceListFunc optionally appends dynamically discovered concrete
// resources to resources/list.
type ResourceListFunc func(ctx context.Context) ([]Resource, error)

// RegisterResource registers a static resource and its read handler.
func (s *Server) RegisterResource(r Resource, h ResourceHandler) error {
	if strings.TrimSpace(r.URI) == "" {
		return errors.New("resource uri is required")
	}
	if strings.TrimSpace(r.Name) == "" {
		r.Name = r.URI
	}
	if h == nil {
		return errors.New("resource handler is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	replaced := false
	for i := range s.resources {
		if s.resources[i].URI == r.URI {
			s.resources[i] = r
			replaced = true
			break
		}
	}
	if !replaced {
		s.resources = append(s.resources, r)
	}
	s.resourceHandlers[r.URI] = h
	return nil
}

// RegisterResourceTemplate registers a URI template and its read handler.
func (s *Server) RegisterResourceTemplate(rt ResourceTemplate, h ResourceTemplateHandler) error {
	if strings.TrimSpace(rt.URITemplate) == "" {
		return errors.New("resource template uriTemplate is required")
	}
	if strings.TrimSpace(rt.Name) == "" {
		rt.Name = rt.URITemplate
	}
	if h == nil {
		return errors.New("resource template handler is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	replaced := false
	for i := range s.resourceTemplates {
		if s.resourceTemplates[i].URITemplate == rt.URITemplate {
			s.resourceTemplates[i] = rt
			replaced = true
			break
		}
	}
	if !replaced {
		s.resourceTemplates = append(s.resourceTemplates, rt)
	}
	s.templateHandlers[rt.URITemplate] = h
	return nil
}

// SetResourceLister sets an optional callback that contributes dynamic
// concrete resources to resources/list.
func (s *Server) SetResourceLister(fn ResourceListFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resourceLister = fn
}

// ResourceCount returns the number of static resources registered.
func (s *Server) ResourceCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.resources)
}

// ResourceTemplateCount returns the number of resource templates registered.
func (s *Server) ResourceTemplateCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.resourceTemplates)
}

func (s *Server) resourcesListResponse(ctx context.Context, id json.RawMessage) *Message {
	s.mu.RLock()
	list := make([]Resource, len(s.resources))
	copy(list, s.resources)
	lister := s.resourceLister
	s.mu.RUnlock()

	if lister != nil {
		dyn, err := lister(ctx)
		if err != nil {
			return errorResponse(id, CodeInternalError, "resources/list: "+err.Error())
		}
		seen := make(map[string]bool, len(list))
		for _, r := range list {
			seen[r.URI] = true
		}
		for _, r := range dyn {
			if !seen[r.URI] {
				seen[r.URI] = true
				list = append(list, r)
			}
		}
	}
	if list == nil {
		list = []Resource{}
	}
	type body struct {
		Resources []Resource `json:"resources"`
	}
	b, err := json.Marshal(body{Resources: list})
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal resources list: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func (s *Server) resourceTemplatesListResponse(id json.RawMessage) *Message {
	s.mu.RLock()
	templates := make([]ResourceTemplate, len(s.resourceTemplates))
	copy(templates, s.resourceTemplates)
	s.mu.RUnlock()
	if templates == nil {
		templates = []ResourceTemplate{}
	}
	type body struct {
		ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
	}
	b, err := json.Marshal(body{ResourceTemplates: templates})
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal resource templates: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

type resourceReadParams struct {
	URI string `json:"uri"`
}

func (s *Server) resourcesReadResponse(ctx context.Context, id, paramsRaw json.RawMessage) (resp *Message) {
	var p resourceReadParams
	if err := json.Unmarshal(paramsRaw, &p); err != nil {
		return errorResponse(id, CodeInvalidParams, "resources/read: "+err.Error())
	}
	uri := strings.TrimSpace(p.URI)
	if uri == "" {
		return errorResponse(id, CodeInvalidParams, "resources/read: uri is required")
	}

	defer func() {
		if r := recover(); r != nil {
			resp = errorResponse(id, CodeInternalError, fmt.Sprintf("resource handler panicked: %v", r))
		}
	}()

	s.mu.RLock()
	direct, ok := s.resourceHandlers[uri]
	templates := make([]ResourceTemplate, len(s.resourceTemplates))
	copy(templates, s.resourceTemplates)
	tplHandlers := make(map[string]ResourceTemplateHandler, len(s.templateHandlers))
	for k, v := range s.templateHandlers {
		tplHandlers[k] = v
	}
	s.mu.RUnlock()

	var (
		contents []ResourceContents
		err      error
		matched  bool
	)
	if ok {
		matched = true
		contents, err = direct(ctx, uri)
	} else {
		for _, rt := range templates {
			if vars, m := matchURITemplate(rt.URITemplate, uri); m {
				if h, hok := tplHandlers[rt.URITemplate]; hok {
					matched = true
					contents, err = h(ctx, uri, vars)
					break
				}
			}
		}
	}

	if !matched {
		return errorResponse(id, CodeResourceNotFound, "resource not found: "+uri)
	}
	if err != nil {
		if errors.Is(err, ErrResourceNotFound) {
			return errorResponse(id, CodeResourceNotFound, err.Error())
		}
		return errorResponse(id, CodeInternalError, "resources/read: "+err.Error())
	}
	if contents == nil {
		contents = []ResourceContents{}
	}
	type body struct {
		Contents []ResourceContents `json:"contents"`
	}
	b, merr := json.Marshal(body{Contents: contents})
	if merr != nil {
		return errorResponse(id, CodeInternalError, "marshal resource contents: "+merr.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

// matchURITemplate matches RFC 6570 level-1 path templates like
// "uta://sessions/{id}/trajectory" against a concrete URI.
func matchURITemplate(tpl, uri string) (map[string]string, bool) {
	tplScheme, tplRest, ok1 := strings.Cut(tpl, "://")
	uriScheme, uriRest, ok2 := strings.Cut(uri, "://")
	if !ok1 || !ok2 || tplScheme != uriScheme {
		return nil, false
	}
	tplParts := strings.Split(tplRest, "/")
	uriParts := strings.Split(uriRest, "/")
	if len(tplParts) != len(uriParts) {
		return nil, false
	}
	vars := map[string]string{}
	for i, tp := range tplParts {
		up := uriParts[i]
		if strings.HasPrefix(tp, "{") && strings.HasSuffix(tp, "}") && len(tp) > 2 {
			name := tp[1 : len(tp)-1]
			decoded, err := url.PathUnescape(up)
			if err != nil {
				decoded = up
			}
			if decoded == "" {
				return nil, false
			}
			vars[name] = decoded
			continue
		}
		if tp != up {
			return nil, false
		}
	}
	return vars, true
}
