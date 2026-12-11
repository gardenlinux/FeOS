// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gardenlinux/feos/go/baseline"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/ca"
	"github.com/gardenlinux/feos/kubernetes/internal/sink"
)

// OpenAPI is the sandbox API's OpenAPI 3.1 document, made from its routes
// (routes), the baseline's tool schemas and the types it answers with:
// what GET /v1/openapi.json serves, and
// docs/architecture/sandbox-api.openapi.json, which make -C kubernetes
// openapi writes.
func OpenAPI() ([]byte, error) {
	d, err := document()
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// The part of OpenAPI's object model the document uses. Structs keep the
// order of an object's fields; a map's keys come sorted.
type (
	schema map[string]any

	oaDocument struct {
		OpenAPI    string                 `json:"openapi"`
		Info       oaInfo                 `json:"info"`
		Servers    []oaServer             `json:"servers"`
		Security   []oaRequirement        `json:"security"`
		Tags       []oaTag                `json:"tags"`
		Paths      map[string]*oaPathItem `json:"paths"`
		Components oaComponents           `json:"components"`
	}
	oaInfo struct {
		Title       string    `json:"title"`
		Description string    `json:"description"`
		License     oaLicense `json:"license"`
		Version     string    `json:"version"`
	}
	oaLicense struct {
		Name       string `json:"name"`
		Identifier string `json:"identifier"`
	}
	oaServer struct {
		URL         string `json:"url"`
		Description string `json:"description"`
	}
	oaRequirement map[string][]string
	oaTag         struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	oaPathItem struct {
		Get    *oaOperation `json:"get,omitempty"`
		Put    *oaOperation `json:"put,omitempty"`
		Post   *oaOperation `json:"post,omitempty"`
		Delete *oaOperation `json:"delete,omitempty"`
		Patch  *oaOperation `json:"patch,omitempty"`
	}
	oaOperation struct {
		Tags        []string       `json:"tags"`
		Summary     string         `json:"summary"`
		Description string         `json:"description,omitempty"`
		OperationID string         `json:"operationId"`
		Parameters  []oaParameter  `json:"parameters,omitempty"`
		RequestBody *oaRequestBody `json:"requestBody,omitempty"`
		Responses   map[string]any `json:"responses"`
		// Security is nil for the document's, empty for none.
		Security *[]oaRequirement `json:"security,omitempty"`
		Access   *oaAccess        `json:"x-feos-access,omitempty"`
		Tools    []string         `json:"x-feos-tools,omitempty"`
	}
	// oaAccess is the right on the sandbox an operation needs.
	oaAccess struct {
		Resource string `json:"resource"`
		Verb     string `json:"verb"`
	}
	oaParameter struct {
		Name        string `json:"name"`
		In          string `json:"in"`
		Description string `json:"description,omitempty"`
		Required    bool   `json:"required,omitempty"`
		Schema      schema `json:"schema"`
	}
	oaRequestBody struct {
		Description string             `json:"description,omitempty"`
		Required    bool               `json:"required,omitempty"`
		Content     map[string]oaMedia `json:"content"`
	}
	oaMedia struct {
		Schema schema `json:"schema,omitempty"`
	}
	oaResponse struct {
		Description string              `json:"description"`
		Headers     map[string]oaHeader `json:"headers,omitempty"`
		Content     map[string]oaMedia  `json:"content,omitempty"`
	}
	oaHeader struct {
		Description string `json:"description"`
		Required    bool   `json:"required,omitempty"`
		Schema      schema `json:"schema"`
	}
	oaRef struct {
		Ref string `json:"$ref"`
	}
	oaComponents struct {
		Schemas         map[string]schema     `json:"schemas"`
		Responses       map[string]oaResponse `json:"responses"`
		SecuritySchemes map[string]oaScheme   `json:"securitySchemes"`
	}
	oaScheme struct {
		Type         string `json:"type"`
		Scheme       string `json:"scheme"`
		BearerFormat string `json:"bearerFormat"`
		Description  string `json:"description"`
	}
)

// The schemas the routes answer with and take, from the types that encode
// and decode them, and the description of each.
var componentTypes = []struct {
	name string
	t    reflect.Type
	text string
}{
	{"ToolAnswer", reflect.TypeFor[answer](), fmt.Sprintf("A tool that ran, whatever its exit code. output is cut at %d bytes.", baseline.MaxToolOutput)},
	{"ToolList", reflect.TypeFor[toolList](), "The tools, as MCP's tools/list serves them."},
	{"Exposed", reflect.TypeFor[exposed](), "A port of the sandbox, served on the internet or no longer."},
	{"Error", reflect.TypeFor[apiError](), "An error."},
	{"ServiceCertificateRequest", reflect.TypeFor[sink.Request](), "The sink's request for its certificate."},
	{"ServiceCertificate", reflect.TypeFor[sink.Answer](), "The sink's certificate."},
}

func document() (*oaDocument, error) {
	tools, err := toolSchemas()
	if err != nil {
		return nil, err
	}
	comps, err := components()
	if err != nil {
		return nil, err
	}
	rts := routes()
	d := &oaDocument{
		OpenAPI: "3.1.0",
		Info: oaInfo{
			Title: "FeOS sandbox API",
			Description: "FeOS's tools in a sandbox of a Kubernetes cluster, at the control plane's sandbox API (ADR 0070). " +
				"A sandbox's address is " + sandboxPath + ": its tools are REST routes below it, and it is an MCP server at /mcp. " +
				"The sandbox itself is an object of the cluster's API, sandboxes." + sandboxv1.GroupVersion.Group + "; " +
				"the kinds' schemas are the CRDs' own (kubectl explain sandbox.spec).\n\n" +
				"Every operation on a sandbox takes a service account's token for the audience " + Audience + " (sandboxToken) " +
				"and needs a right on the sandbox, which its x-feos-access names: a subresource of sandboxes and a verb, " +
				"as a SubjectAccessReview asks. " +
				fmt.Sprintf("A call to a paused or hibernated sandbox wakes it first and waits up to %d minutes. ", int(defaultWakeTimeout.Minutes())) +
				`A tool that ran answers 200 whatever its exit code; an error is {"error": "…"} with one of the codes the operation names, ` +
				"and so are a path the API does not serve (404) and a method a path does not take (405, with Allow). " +
				"The one exception is MCP's transport at /mcp, whose own refusals are the MCP SDK's plain text. " +
				"A JSON body is taken whatever its Content-Type.\n\n" +
				"This document is made from the sandbox API's code (kubernetes/internal/sandboxapi). How an application calls it, with its token, " +
				"its CA and its errors' retries: docs/architecture/guide.html; a sandbox as an MCP server: docs/architecture/mcp.html.",
			License: oaLicense{Name: "Apache-2.0", Identifier: "Apache-2.0"},
			// The API's version, the first segment of its paths.
			Version: "v1",
		},
		Servers: []oaServer{{URL: "https://feos-sandbox-api.feos-system.svc",
			Description: "Inside the cluster: the Service feos-sandbox-api in the installation's namespace, feos-system here; " +
				"an installation in another namespace is at its own. The certificate is the installation's CA's, whose roots every namespace has " +
				"in the ConfigMap " + ca.ConfigMapName + " (ca.crt). --external-url names an address outside the cluster, if the installation has one."}},
		Security: []oaRequirement{{"sandboxToken": {}}},
		Tags: []oaTag{
			{tagCommands, "Commands in the sandbox's container."},
			{tagFiles, "The sandbox's files: read, write, edit, list."},
			{tagSearch, "File contents and file names."},
			{tagProcesses, "Background processes that outlive a call."},
			{tagNetwork, "The web, through the sandbox's network."},
			{tagMCP, "The sandbox as an MCP server."},
			{tagPorts, "The sandbox's ports: forwarded to a caller, or served on the internet."},
			{tagMeta, "The sandbox API itself, without a token."},
			{tagSink, "The installation's sink's certificate (ADR 0072)."},
		},
		Paths:      map[string]*oaPathItem{},
		Components: comps,
	}
	rights := rightsOf(rts)
	for i := range rts {
		rt := &rts[i]
		op, err := operation(rt, tools, rights)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rt.pattern(), err)
		}
		p := wildcard.ReplaceAllString(rt.path, "{$1}")
		if d.Paths[p] == nil {
			d.Paths[p] = &oaPathItem{}
		}
		if err := d.Paths[p].set(rt.method, op); err != nil {
			return nil, fmt.Errorf("%s: %w", rt.pattern(), err)
		}
	}
	return d, nil
}

// pathParam finds the values in a pattern's path; wildcard the one that
// spans segments, which OpenAPI's paths name like any other.
var (
	pathParam = regexp.MustCompile(`\{(\w+)(?:\.\.\.)?\}`)
	wildcard  = regexp.MustCompile(`\{(\w+)\.\.\.\}`)
)

func (p *oaPathItem) set(method string, op *oaOperation) error {
	var slot **oaOperation
	switch method {
	case "GET":
		slot = &p.Get
	case "PUT":
		slot = &p.Put
	case "POST":
		slot = &p.Post
	case "DELETE":
		slot = &p.Delete
	case "PATCH":
		slot = &p.Patch
	default:
		return fmt.Errorf("no method %q in the document", method)
	}
	if *slot != nil {
		return fmt.Errorf("a second operation %s", method)
	}
	*slot = op
	return nil
}

// toolSchemas are the baseline's input schemas, decoded, by tool.
func toolSchemas() (map[string]schema, error) {
	out := map[string]schema{}
	for _, s := range baseline.Specs() {
		var m schema
		if err := json.Unmarshal(s.InputSchema, &m); err != nil {
			return nil, fmt.Errorf("the schema of the tool %s: %w", s.Name, err)
		}
		out[s.Name] = m
	}
	return out, nil
}

// rightsOf are the tools' rights: their routes'.
func rightsOf(rts []route) map[string]right {
	out := map[string]right{}
	for _, rt := range rts {
		for _, c := range rt.calls {
			out[c.tool] = right{rt.sub, rt.verb}
		}
	}
	return out
}

func operation(rt *route, tools map[string]schema, rights map[string]right) (*oaOperation, error) {
	op := &oaOperation{OperationID: rt.op, Tags: []string{rt.tag}, Summary: rt.summary, Responses: map[string]any{}}
	var text []string
	if rt.text != "" {
		text = append(text, rt.text)
	}
	for _, c := range rt.calls {
		desc, ok := description(c.tool)
		if !ok {
			return nil, fmt.Errorf("no tool %s in the baseline", c.tool)
		}
		if op.OperationID == "" {
			op.OperationID = c.tool
		}
		if op.Summary == "" {
			op.Summary = firstSentence(desc)
		}
		if len(rt.calls) > 1 {
			text = append(text, fmt.Sprintf("kind=%s (%s): %s", c.kind, c.tool, desc))
			op.Tools = append(op.Tools, c.tool)
		} else {
			text = append(text, desc)
		}
	}
	if op.Summary == "" {
		op.Summary = firstSentence(rt.text)
	}
	if rt.out == outMCP {
		text = append(text, mcpText(rights)...)
	}
	if rt.note != "" {
		text = append(text, rt.note)
	}
	if rt.sub != "" {
		op.Access = &oaAccess{Resource: "sandboxes/" + rt.sub, Verb: rt.verb}
		text = append(text, fmt.Sprintf("Right: %s on sandboxes/%s.", rt.verb, rt.sub))
	}
	op.Description = strings.Join(text, "\n\n")
	switch rt.token {
	case noToken:
		op.Security = &[]oaRequirement{}
	case sinkToken:
		op.Security = &[]oaRequirement{{"sinkToken": {}}}
	}

	var err error
	if op.Parameters, err = parameters(rt, tools); err != nil {
		return nil, err
	}
	if op.RequestBody, err = requestBody(rt, tools); err != nil {
		return nil, err
	}
	maps.Copy(op.Responses, answers(rt.out))
	for _, code := range rt.errs {
		e, ok := errorDocs()[code]
		if !ok {
			return nil, fmt.Errorf("no error %d in the document", code)
		}
		op.Responses[strconv.Itoa(code)] = oaRef{"#/components/responses/" + e.name}
	}
	return op, nil
}

// description is a baseline tool's description.
func description(tool string) (string, bool) {
	for _, s := range baseline.Specs() {
		if s.Name == tool {
			return s.Description, true
		}
	}
	return "", false
}

// firstSentence is a description's first sentence, without its period.
func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSuffix(s, ".")
}

// mcpText says how the MCP server works, and which right each tool needs.
func mcpText(rights map[string]right) []string {
	var order []right
	byRight := map[right][]string{}
	for _, s := range baseline.Specs() {
		r, ok := rights[s.Name]
		if !ok {
			r = right{subExec, "create"}
		}
		if byRight[r] == nil {
			order = append(order, r)
		}
		byRight[r] = append(byRight[r], s.Name)
	}
	var each []string
	for _, r := range order {
		each = append(each, fmt.Sprintf("%s: %s on sandboxes/%s", and(byRight[r]), r.verb, r.sub))
	}
	each = append(each, fmt.Sprintf("expose_port and unexpose_port: create on sandboxes/%s, when the installation serves ports "+
		"and the sandbox's exposeByCall is not %s", subExpose, sandboxv1.ExposeByCallDenied))
	return []string{
		"Every sandbox is an MCP server of its own, over MCP's Streamable HTTP transport, stateless: no session outlives a request, " +
			"so a client reconnects freely. The body is a JSON-RPC message of MCP; the answer is its responses as server-sent events. " +
			"Accept names both application/json and text/event-stream, Content-Type is application/json. " +
			"GET and DELETE answer 405 (Allow: POST): there is no session to listen on or to end.",
		"tools/list answers the tools the caller's rights admit, and every call is checked again. " + strings.Join(each, "; ") +
			". A caller with none of them gets 403. An access review the cluster does not answer fails the request with 502; " +
			"at a tools/call, the call's result is an error that says so.",
		"A tool's result is a text rendered for a model (line numbers, a truncation marker, the exit code), and an image when read returned one; " +
			"isError when the tool failed. A request with a progressToken gets a progress notification every 10 s and for every chunk of output; " +
			"a cancelled request cancels the call. kubectl sandbox mcp serves the same server on standard input and output.",
	}
}

// and lists names in a sentence.
func and(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// pathDocs describe the paths' values that are no tool's argument as it
// is: the sandbox, a file's absolute path, a port.
var pathDocs = map[string]oaParameter{
	"namespace": {Description: "The sandbox's namespace.", Schema: schema{"type": "string"}},
	"name":      {Description: "The sandbox's name.", Schema: schema{"type": "string"}},
	"path": {Description: "A path in the sandbox, absolute, without its leading slash: …/files/etc/hosts is /etc/hosts. " +
		"It spans segments, its slashes as they are.", Schema: schema{"type": "string"}},
	"port": {Description: "The port, 1 to 65535.", Schema: schema{"type": "integer", "minimum": 1, "maximum": 65535}},
}

func parameters(rt *route, tools map[string]schema) ([]oaParameter, error) {
	var out []oaParameter
	for _, m := range pathParam.FindAllStringSubmatch(rt.path, -1) {
		name := m[1]
		p, ok := pathDocs[name]
		if !ok {
			s, err := pathArg(rt, tools, name)
			if err != nil {
				return nil, err
			}
			p.Description, _ = s["description"].(string)
			p.Schema = without(s, "description")
		}
		p.Name, p.In, p.Required, p.Schema = name, "path", true, maps.Clone(p.Schema)
		out = append(out, p)
	}
	if rt.out == outUpgrade {
		out = append(out,
			oaParameter{Name: "Connection", In: "header", Required: true, Description: "Upgrade, as HTTP/1.1 asks of an upgrade.",
				Schema: schema{"type": "string", "const": "Upgrade"}},
			oaParameter{Name: "Upgrade", In: "header", Required: true, Description: "The port forward's protocol.",
				Schema: schema{"type": "string", "const": upgradeProtocol}})
	}
	if len(rt.calls) > 1 {
		var kinds []string
		for _, c := range rt.calls {
			kinds = append(kinds, c.kind+" ("+c.tool+")")
		}
		var enum []any
		for _, c := range rt.calls {
			enum = append(enum, c.kind)
		}
		out = append(out, oaParameter{Name: "kind", In: "query",
			Description: fmt.Sprintf("What the route calls: %s; %s when kind names neither.", strings.Join(kinds, " or "), rt.calls[0].kind),
			Schema:      schema{"type": "string", "enum": enum, "default": rt.calls[0].kind}})
	}
	qs, err := queryParameters(rt, tools)
	if err != nil {
		return nil, err
	}
	return append(out, qs...), nil
}

// pathArg is the schema of the tool's argument a path's value gives.
func pathArg(rt *route, tools map[string]schema, name string) (schema, error) {
	for _, c := range rt.calls {
		for _, a := range c.path {
			if a.name == name {
				if s := property(tools[c.tool], a.arg); s != nil {
					return s, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("no tool takes the path's {%s}", name)
}

// queryParameters are the arguments the route's calls take from the query.
// A parameter that several calls take is one, whose description says what
// each does with it.
func queryParameters(rt *route, tools map[string]schema) ([]oaParameter, error) {
	type use struct {
		c        *call
		s        schema
		required bool
	}
	var names []string
	uses := map[string][]use{}
	for i := range rt.calls {
		c := &rt.calls[i]
		for _, a := range c.query {
			s := property(tools[c.tool], a.arg)
			if s == nil {
				return nil, fmt.Errorf("%s takes no argument %s", c.tool, a.arg)
			}
			req, _ := tools[c.tool]["required"].([]any)
			if uses[a.name] == nil {
				names = append(names, a.name)
			}
			uses[a.name] = append(uses[a.name], use{c, s, slices.Contains(req, any(a.arg))})
		}
	}
	var out []oaParameter
	for _, n := range names {
		us := uses[n]
		p := oaParameter{Name: n, In: "query", Required: len(us) == len(rt.calls)}
		var texts []string
		types := map[any]bool{}
		defaults := map[any]bool{}
		for _, u := range us {
			p.Required = p.Required && u.required
			types[u.s["type"]] = true
			defaults[defaultOf(u.s)] = true
			text, _ := u.s["description"].(string)
			if len(rt.calls) > 1 {
				text = fmt.Sprintf("kind=%s (%s): %s", u.c.kind, u.c.tool, text)
			}
			texts = append(texts, text)
		}
		p.Description = strings.Join(texts, "; ")
		p.Schema = schema{"type": "string"}
		if len(types) == 1 {
			p.Schema = without(us[0].s, "description")
			if len(defaults) == 1 {
				if d := defaultOf(us[0].s); d != nil {
					p.Schema["default"] = d
				}
			}
		}
		if p.Schema["type"] == "integer" {
			// queryInt: a count, never negative.
			p.Schema["minimum"] = 0
		}
		out = append(out, p)
	}
	return out, nil
}

// property is the schema of a tool's argument; nil for one it does not
// take.
func property(tool schema, arg string) schema {
	props, _ := tool["properties"].(map[string]any)
	s, _ := props[arg].(map[string]any)
	return s
}

// without is a copy of s without the keys.
func without(s schema, keys ...string) schema {
	out := maps.Clone(s)
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// defaultIn is a default the baseline's descriptions name: "(default:
// 500)", "(default 120)".
var defaultIn = regexp.MustCompile(`\(default:? (\d+)\b`)

// defaultOf is the default an argument's description names; nil for none.
func defaultOf(s schema) any {
	text, _ := s["description"].(string)
	if m := defaultIn.FindStringSubmatch(text); m != nil {
		n, err := strconv.Atoi(m[1])
		if err == nil {
			return n
		}
	}
	return nil
}

func requestBody(rt *route, tools map[string]schema) (*oaRequestBody, error) {
	jsonBody := func(s schema) map[string]oaMedia { return map[string]oaMedia{"application/json": {Schema: s}} }
	switch rt.in {
	case inBytes:
		return &oaRequestBody{Required: true, Content: map[string]oaMedia{"application/octet-stream": {}},
			Description: fmt.Sprintf("The file's bytes, at most %d KiB (less a few bytes for the path): what one write carries into the sandbox. "+
				"A larger body is refused with 413 before it is read whole, by its Content-Length when it has one; "+
				"the sandbox has no append, so a larger file is not written in parts that a call could see half done. "+
				"Any Content-Type is taken.", baseline.MaxGuestRequest>>10)}, nil
	case inPort:
		var s schema
		if err := json.Unmarshal(exposeSchema, &s); err != nil {
			return nil, fmt.Errorf("the expose tools' schema: %w", err)
		}
		return &oaRequestBody{Required: true, Content: jsonBody(s),
			Description: fmt.Sprintf("The port, as the MCP tool takes it; at most %d KiB.", maxExposeBody>>10)}, nil
	case inMCP:
		return &oaRequestBody{Required: true, Content: jsonBody(schema{"type": []any{"object", "array"}}),
			Description: "A JSON-RPC 2.0 message of MCP, or a batch of them."}, nil
	case inCSR:
		return &oaRequestBody{Required: true, Content: jsonBody(schema{"$ref": "#/components/schemas/ServiceCertificateRequest"}),
			Description: fmt.Sprintf("At most %d KiB.", sink.MaxRequest>>10)}, nil
	}
	for _, c := range rt.calls {
		if !c.body {
			continue
		}
		// The tool's schema, but for the arguments the path gives.
		s := maps.Clone(tools[c.tool])
		props, _ := s["properties"].(map[string]any)
		props = maps.Clone(props)
		req, _ := s["required"].([]any)
		for _, a := range c.path {
			delete(props, a.arg)
			req = slices.DeleteFunc(slices.Clone(req), func(v any) bool { return v == a.arg })
		}
		for k, v := range props {
			p, _ := v.(map[string]any)
			if d := defaultOf(p); d != nil {
				p = maps.Clone(p)
				p["default"] = d
				props[k] = p
			}
		}
		s["properties"] = props
		if len(req) > 0 {
			s["required"] = req
		} else {
			delete(s, "required")
		}
		desc := fmt.Sprintf("The tool's arguments, at most %d MiB.", maxBody>>20)
		if len(c.path) > 0 {
			var names []string
			for _, a := range c.path {
				names = append(names, a.arg)
			}
			desc = fmt.Sprintf("The tool's arguments but %s, which the path gives.", and(names))
		}
		return &oaRequestBody{Required: len(req) > 0, Content: jsonBody(s), Description: desc}, nil
	}
	return nil, nil
}

// answers are a route's answers when it succeeds, and those of a handler
// that answers in text.
func answers(out output) map[string]any {
	ref := func(name string) map[string]oaMedia {
		return map[string]oaMedia{"application/json": {Schema: schema{"$ref": "#/components/schemas/" + name}}}
	}
	text := func(desc string) oaResponse {
		return oaResponse{Description: desc, Content: map[string]oaMedia{"text/plain": {Schema: schema{"type": "string"}}}}
	}
	switch out {
	case outTool:
		return map[string]any{"200": oaResponse{Description: "The tool ran: its answer, whatever its exit code.", Content: ref("ToolAnswer")}}
	case outEmpty:
		return map[string]any{"200": oaResponse{Description: "The sandbox API serves."}}
	case outTools:
		return map[string]any{"200": oaResponse{Description: "The tools.", Content: ref("ToolList")}}
	case outDocument:
		return map[string]any{"200": oaResponse{Description: "This document.",
			Content: map[string]oaMedia{"application/json": {Schema: schema{"type": "object"}}}}}
	case outExposed:
		return map[string]any{"200": oaResponse{Description: "The port, and where it is served.", Content: ref("Exposed")}}
	case outUpgrade:
		return map[string]any{"101": oaResponse{
			Description: "Switching Protocols: the connection is a TCP pipe to the port until either side closes it.",
			Headers: map[string]oaHeader{
				"Connection": {Description: "Upgrade.", Required: true, Schema: schema{"type": "string", "const": "Upgrade"}},
				"Upgrade":    {Description: "The port forward's protocol.", Required: true, Schema: schema{"type": "string", "const": upgradeProtocol}},
			}}}
	case outMCP:
		return map[string]any{
			"200": oaResponse{Description: "The JSON-RPC responses, and the notifications on the way (progress), as server-sent events.",
				Content: map[string]oaMedia{"text/event-stream": {Schema: schema{"type": "string"}}}},
			"202": oaResponse{Description: "Accepted: the body held notifications or responses alone."},
			"400": text("Not a request MCP's handler takes: Accept without both media types, a protocol version it does not speak " +
				"(MCP-Protocol-Version), a body that is no JSON-RPC message."),
			"413": text(fmt.Sprintf("A body larger than %d MiB.", mcp.DefaultMaxRequestBodyBytes>>20)),
			"415": text("A Content-Type other than application/json."),
		}
	case outCertificate:
		return map[string]any{"200": oaResponse{Description: "The sink's certificate.", Content: ref("ServiceCertificate")}}
	}
	return nil
}

// errorDoc is an error code's response in the document.
type errorDoc struct {
	name string
	resp oaResponse
}

// errorDocs are the error codes the routes answer with: what each means at
// the routes that use it.
func errorDocs() map[int]errorDoc {
	body := map[string]oaMedia{"application/json": {Schema: schema{"$ref": "#/components/schemas/Error"}}}
	e := func(name, desc string, headers map[string]oaHeader) errorDoc {
		return errorDoc{name, oaResponse{Description: desc, Headers: headers, Content: body}}
	}
	retry := func(desc string) map[string]oaHeader {
		return map[string]oaHeader{"Retry-After": {Description: desc, Schema: schema{"type": "integer"}}}
	}
	return map[int]errorDoc{
		400: e("BadRequest", "The request is not one the route takes, and nothing ran: arguments the tool does not take, "+
			"a count that is negative, a body that is no JSON, a port that is none, or none the installation serves.", nil),
		401: e("Unauthorized", fmt.Sprintf("No token, or one the cluster does not take for the route's audience: %s, "+
			"or %s at the sink's route.", Audience, sink.Audience),
			map[string]oaHeader{"WWW-Authenticate": {Required: true, Schema: schema{"type": "string"},
				Description: fmt.Sprintf(`The challenge, whose realm is the route's audience: %s; at the sink's route Bearer realm="%s".`, realm, sink.Audience)}}),
		403: e("Forbidden", "The caller does not have the right the operation names (x-feos-access) on the sandbox; "+
			"at /mcp, the right of any tool. At the sink's route: the token is not the sink's.", nil),
		404: e("NotFound", "No sandbox of that name in the namespace.", nil),
		409: e("Conflict", fmt.Sprintf("The sandbox is %s, %s or %s, and is not woken; its conditions say why. "+
			"At the expose routes: the sandbox's exposeByCall is %s.", sandboxv1.PhaseExpired, sandboxv1.PhaseFailed,
			sandboxv1.PhaseLost, sandboxv1.ExposeByCallDenied), nil),
		413: e("PayloadTooLarge", fmt.Sprintf("The request is larger than the route takes, and nothing ran: a JSON body over %d MiB "+
			"(at the expose route %d KiB, at the sink's %d KiB); a file over %d KiB, the most one write carries into the sandbox; "+
			"a command or edits over that too.", maxBody>>20, maxExposeBody>>10, sink.MaxRequest>>10, baseline.MaxGuestRequest>>10), nil),
		426: e("UpgradeRequired", "A port forward that is not an HTTP/1.1 request with Upgrade: "+upgradeProtocol+".", nil),
		429: e("TooManyRequests", "Too many certificates of the sink.", retry("Seconds until the sink may ask again.")),
		502: e("BadGateway", "The cluster did not answer the token review or the access review, so whether the caller may is unknown; "+
			"or the call failed on the sandbox's node or in its guest, or the port forward found nothing listening; "+
			"at the expose routes, the sandbox's status could not be written.", retry("5 when the node was unavailable or busy: call again.")),
		503: e("ServiceUnavailable", fmt.Sprintf("The sandbox did not come up within %d minutes, or its node is not connected: "+
			"call again; the sandbox's Ready condition says why.", int(defaultWakeTimeout.Minutes())), nil),
		504: e("GatewayTimeout", fmt.Sprintf("The tool ran past its timeout, %d s or bash's own: give a larger timeout, "+
			"or start the command with process_start.", int(baseline.DefaultTimeout.Seconds())), nil),
	}
}

func components() (oaComponents, error) {
	c := oaComponents{
		Schemas:   map[string]schema{},
		Responses: map[string]oaResponse{},
		SecuritySchemes: map[string]oaScheme{
			"sandboxToken": {Type: "http", Scheme: "bearer", BearerFormat: "JWT",
				Description: fmt.Sprintf("A Kubernetes service account's token for the audience %s, checked by a TokenReview: "+
					"a projected token in a pod, or kubectl create token <service account> --audience %s. "+
					"A person calls as a service account of the sandbox's namespace. "+
					"An operation on a sandbox needs a right on it too, its x-feos-access, checked by a SubjectAccessReview.", Audience, Audience)},
			"sinkToken": {Type: "http", Scheme: "bearer", BearerFormat: "JWT",
				Description: fmt.Sprintf("The token of the installation's sink's service account (--sink-service-account) "+
					"for the audience %s.", sink.Audience)},
		},
	}
	for _, t := range componentTypes {
		s, err := schemaOf(t.t)
		if err != nil {
			return c, err
		}
		s["description"] = t.text
		c.Schemas[t.name] = s
	}
	for _, e := range errorDocs() {
		c.Responses[e.name] = e.resp
	}
	return c, nil
}

// schemaOf is the JSON schema of what encoding/json makes of a value of the
// type t: a struct's fields by their JSON names, required unless
// omitempty, described by their doc tags.
func schemaOf(t reflect.Type) (schema, error) {
	switch k := t.Kind(); {
	case t == reflect.TypeFor[json.RawMessage]():
		return schema{}, nil
	case k == reflect.Pointer:
		return schemaOf(t.Elem())
	case k == reflect.Slice && t.Elem().Kind() == reflect.Uint8:
		return schema{"type": "string", "contentEncoding": "base64"}, nil
	case k == reflect.Slice:
		items, err := schemaOf(t.Elem())
		if err != nil {
			return nil, err
		}
		return schema{"type": "array", "items": items}, nil
	case k == reflect.String:
		return schema{"type": "string"}, nil
	case k == reflect.Bool:
		return schema{"type": "boolean"}, nil
	case k >= reflect.Int && k <= reflect.Uint64:
		return schema{"type": "integer"}, nil
	case k == reflect.Struct:
		props := schema{}
		var required []string
		for i := range t.NumField() {
			f := t.Field(i)
			name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || name == "-" {
				continue
			}
			if name == "" {
				name = f.Name
			}
			s, err := schemaOf(f.Type)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", t.Name(), f.Name, err)
			}
			if d := f.Tag.Get("doc"); d != "" {
				s["description"] = d
			}
			props[name] = s
			if !slices.Contains(strings.Split(opts, ","), "omitempty") {
				required = append(required, name)
			}
		}
		s := schema{"type": "object", "properties": props}
		if len(required) > 0 {
			s["required"] = required
		}
		return s, nil
	}
	return nil, fmt.Errorf("no schema for %s", t)
}
