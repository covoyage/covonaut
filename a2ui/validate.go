package a2ui

import (
	"fmt"
	"strings"
)

// ValidationError describes a single structural problem with an A2UI message or
// surface tree. Its JSON form matches the protocol's standard validation error
// payload, allowing it to be returned to an LLM for self-correction.
type ValidationError struct {
	Code      string `json:"code"`
	SurfaceID string `json:"surfaceId,omitempty"`
	Path      string `json:"path,omitempty"`
	Message   string `json:"message"`
}

// Error implements the error interface.
func (e ValidationError) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("%s at %s (surface %q): %s", e.Code, e.Path, e.SurfaceID, e.Message)
	}
	return fmt.Sprintf("%s (surface %q): %s", e.Code, e.SurfaceID, e.Message)
}

// ToClientError converts the validation error into the ClientError wire form
// that a client sends back to the server.
func (e ValidationError) ToClientError() ClientError {
	return ClientError{Code: e.Code, SurfaceID: e.SurfaceID, Path: e.Path, Message: e.Message}
}

func validationErr(surfaceID, path, format string, args ...any) ValidationError {
	return ValidationError{
		Code:      CodeValidationFailed,
		SurfaceID: surfaceID,
		Path:      path,
		Message:   fmt.Sprintf(format, args...),
	}
}

// ValidateEnvelope checks a single server-to-client envelope for structural
// validity against the supplied catalog. The catalog may be nil to skip
// component/function type checks. It returns all problems found.
func ValidateEnvelope(env Envelope, cat *Catalog) []ValidationError {
	var errs []ValidationError

	if env.Kind() == KindUnknown {
		return []ValidationError{validationErr("", "", "envelope contains no recognized message body")}
	}

	switch env.Kind() {
	case KindCreateSurface:
		m := env.CreateSurface
		if m.SurfaceID == "" {
			errs = append(errs, validationErr("", "/createSurface/surfaceId", "surfaceId is required"))
		}
		if m.CatalogID == "" {
			errs = append(errs, validationErr(m.SurfaceID, "/createSurface/catalogId", "catalogId is required"))
		}
	case KindUpdateComponents:
		m := env.UpdateComponents
		if m.SurfaceID == "" {
			errs = append(errs, validationErr("", "/updateComponents/surfaceId", "surfaceId is required"))
		}
		seen := make(map[string]int, len(m.Components))
		for i, c := range m.Components {
			base := fmt.Sprintf("/updateComponents/components/%d", i)
			if c.ID == "" {
				errs = append(errs, validationErr(m.SurfaceID, base+"/id", "component id is required"))
			} else if prev, dup := seen[c.ID]; dup {
				errs = append(errs, validationErr(m.SurfaceID, base+"/id", "duplicate component id %q (already defined at index %d)", c.ID, prev))
			} else {
				seen[c.ID] = i
			}
			if c.Type == "" {
				errs = append(errs, validationErr(m.SurfaceID, base+"/component", "component type is required"))
				continue
			}
			if cat != nil && !cat.HasComponent(c.Type) {
				errs = append(errs, validationErr(m.SurfaceID, base+"/component", "unknown component type %q", c.Type))
			}
			if cat != nil {
				errs = append(errs, validateFunctionCalls(m.SurfaceID, base, c.Props, cat)...)
			}
		}
	case KindUpdateDataModel:
		m := env.UpdateDataModel
		if m.SurfaceID == "" {
			errs = append(errs, validationErr("", "/updateDataModel/surfaceId", "surfaceId is required"))
		}
		if errMsg := validateJSONPointer(m.Path); errMsg != "" {
			errs = append(errs, validationErr(m.SurfaceID, "/updateDataModel/path", "%s", errMsg))
		}
	case KindDeleteSurface:
		m := env.DeleteSurface
		if m.SurfaceID == "" {
			errs = append(errs, validationErr("", "/deleteSurface/surfaceId", "surfaceId is required"))
		}
	}
	return errs
}

func validateJSONPointer(path string) string {
	if path == "" || path == "/" {
		return ""
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Sprintf("invalid JSON pointer %q: must be empty or start with '/'", path)
	}
	for i := 0; i < len(path); i++ {
		if path[i] == '~' {
			if i+1 >= len(path) || (path[i+1] != '0' && path[i+1] != '1') {
				return fmt.Sprintf("invalid JSON pointer escape in %q", path)
			}
			i++
		}
	}
	return ""
}

func validateFunctionCalls(surfaceID, path string, v any, cat *Catalog) []ValidationError {
	if cat == nil || v == nil {
		return nil
	}
	var errs []ValidationError
	switch x := v.(type) {
	case Dynamic:
		if x.Function != nil {
			if x.Function.CallName != "" && !cat.HasFunction(x.Function.CallName) {
				errs = append(errs, validationErr(surfaceID, path, "unknown function %q", x.Function.CallName))
			}
			errs = append(errs, validateFunctionCalls(surfaceID, path+"/args", x.Function.Args, cat)...)
		}
	case FunctionCall:
		if x.CallName != "" && !cat.HasFunction(x.CallName) {
			errs = append(errs, validationErr(surfaceID, path, "unknown function %q", x.CallName))
		}
		errs = append(errs, validateFunctionCalls(surfaceID, path+"/args", x.Args, cat)...)
	case *FunctionCall:
		if x != nil {
			errs = append(errs, validateFunctionCalls(surfaceID, path, *x, cat)...)
		}
	case Action:
		if x.FunctionCall != nil {
			errs = append(errs, validateFunctionCalls(surfaceID, path+"/functionCall", x.FunctionCall, cat)...)
		}
	case map[string]any:
		if name, ok := x["call"].(string); ok && name != "" {
			if _, hasArgs := x["args"]; hasArgs && !cat.HasFunction(name) {
				errs = append(errs, validationErr(surfaceID, path+"/call", "unknown function %q", name))
			}
		}
		for k, val := range x {
			errs = append(errs, validateFunctionCalls(surfaceID, path+"/"+escapeToken(k), val, cat)...)
		}
	case []any:
		for i, item := range x {
			errs = append(errs, validateFunctionCalls(surfaceID, fmt.Sprintf("%s/%d", path, i), item, cat)...)
		}
	}
	return errs
}

// ValidateSurfaceTree checks that a fully assembled surface forms a valid
// component tree: a root must exist, every referenced child must be defined,
// component types must exist in the catalog, and there must be no cycles.
func ValidateSurfaceTree(s *Surface, cat *Catalog) []ValidationError {
	if s == nil {
		return []ValidationError{validationErr("", "", "surface is nil")}
	}
	var errs []ValidationError

	if _, ok := s.Root(); !ok {
		errs = append(errs, validationErr(s.ID, "", "surface has no %q component", RootComponentID))
	}

	for id, c := range s.Components {
		if cat != nil && c.Type != "" && !cat.HasComponent(c.Type) {
			errs = append(errs, validationErr(s.ID, "/"+id, "unknown component type %q", c.Type))
		}
		if cat != nil {
			errs = append(errs, validateFunctionCalls(s.ID, "/"+id, c.Props, cat)...)
		}
		for _, ref := range childRefs(c, cat) {
			if _, ok := s.Components[ref]; !ok {
				errs = append(errs, validationErr(s.ID, "/"+id, "references undefined component %q", ref))
			}
		}
	}

	errs = append(errs, detectCycles(s, cat)...)
	return errs
}

// detectCycles reports components that participate in a child-reference cycle,
// reachable from root.
func detectCycles(s *Surface, cat *Catalog) []ValidationError {
	const (
		white = 0 // unvisited
		gray  = 1 // on the current DFS stack
		black = 2 // fully explored
	)
	color := make(map[string]int, len(s.Components))
	var errs []ValidationError

	var visit func(id string)
	visit = func(id string) {
		c, ok := s.Components[id]
		if !ok {
			return
		}
		color[id] = gray
		for _, ref := range childRefs(c, cat) {
			switch color[ref] {
			case gray:
				errs = append(errs, validationErr(s.ID, "/"+id, "circular reference involving %q", ref))
			case white:
				visit(ref)
			}
		}
		color[id] = black
	}

	if _, ok := s.Root(); ok {
		visit(RootComponentID)
	}
	// Also cover components not reachable from root so cycles elsewhere surface.
	for id := range s.Components {
		if color[id] == white {
			visit(id)
		}
	}
	return errs
}
