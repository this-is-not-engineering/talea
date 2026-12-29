package api

import (
	"encoding/json"

	"github.com/this-is-not-engineering/talea/internal/store"
)

// version is the protocol: v1beta from step 1, v1 at the end of step 5.
const version = "v1beta"

// OpenAPI is the description of /v1, from the table of operations.
func OpenAPI() []byte {
	type obj = map[string]any
	content := func(schema any) obj { return obj{"content": obj{"application/json": obj{"schema": schema}}} }
	answers := func(ok obj) obj {
		ok["description"] = "OK"
		failed := content(obj{"$ref": "#/components/schemas/Error"})
		failed["description"] = "The error object. 401 without a valid credential."
		return obj{"200": ok, "default": failed}
	}
	paths := obj{}
	for _, o := range operations() {
		post := obj{"operationId": o.name, "responses": answers(content(o.out))}
		if o.text != "" {
			post["summary"] = o.text
		}
		body := content(o.in)
		body["required"] = true
		post["requestBody"] = body
		paths["/v1/"+o.name] = obj{"post": post}
	}
	in := func(name string) obj {
		return obj{"name": name, "in": "path", "required": true, "schema": obj{"type": "string"}}
	}
	bytes := obj{"content": obj{"application/octet-stream": obj{"schema": obj{"type": "string", "format": "binary"}}}}
	paths["/v1/repos/{owner}/{name}/blobs"] = obj{"put": obj{
		"operationId": "upload", "summary": "Keep bytes for 24 hours, for a content_id of changeset_create.",
		"parameters": []obj{in("owner"), in("name")}, "requestBody": bytes,
		"responses": answers(content(schemaOf[uploaded]())),
	}}
	paths["/v1/repos/{owner}/{name}/import"] = obj{"put": obj{
		"operationId": "import_bundle", "summary": "Import a git bundle, with Content-Length.",
		"parameters": []obj{in("owner"), in("name")}, "requestBody": bytes,
		"responses": answers(content(schemaOf[store.Import]())),
	}}
	lfs := obj{"name": "lfs", "in": "query", "schema": obj{"type": "boolean"}, "description": "Git LFS objects in place of their pointers."}
	paths["/v1/repos/{owner}/{name}/raw/{rev}/{path}"] = obj{"get": obj{
		"operationId": "raw", "summary": "The bytes of a file. A slash in rev is %2F; path may have slashes.",
		"parameters": []obj{in("owner"), in("name"), in("rev"), in("path"), lfs},
		"responses":  answers(obj{"content": bytes["content"]}),
	}}
	paths["/v1/repos/{owner}/{name}/archive/{rev}.tar"] = obj{"get": obj{
		"operationId": "archive", "summary": "A tar of all files of a revision. A slash in rev is %2F.",
		"parameters": []obj{in("owner"), in("name"), in("rev"), lfs},
		"responses":  answers(obj{"content": obj{"application/x-tar": obj{"schema": obj{"type": "string", "format": "binary"}}}}),
	}}
	str := obj{"type": "string"}
	failure := obj{"type": "object", "required": []string{"code", "message", "retry"}, "properties": obj{
		"code": str, "message": str, "retry": obj{"type": "boolean"},
		"retry_after_ms": obj{"type": "integer"}, "details": obj{"type": "object"}}}
	data, err := json.MarshalIndent(obj{
		"openapi": "3.1.0",
		"info": obj{"title": "Talea", "version": version, "description": "Every operation is a POST of one JSON object. " +
			"An id is opaque text: compare it only for equality and do not test its length. " +
			"Every time in a result is in microseconds since 1970, UTC."},
		"security": []obj{{"token": []string{}}},
		"paths":    paths,
		"components": obj{
			"securitySchemes": obj{"token": obj{"type": "http", "scheme": "bearer"}},
			"schemas": obj{"Error": obj{"type": "object", "required": []string{"error"},
				"properties": obj{"error": failure}}},
		},
	}, "", "  ")
	if err != nil {
		panic(err) // schemas and plain maps
	}
	return append(data, '\n')
}
