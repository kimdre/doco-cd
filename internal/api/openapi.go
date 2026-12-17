package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3gen"

	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/config/poll"
	"github.com/kimdre/doco-cd/internal/controlplane"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/restapi"
	"github.com/kimdre/doco-cd/internal/syncwindow"
	"github.com/kimdre/doco-cd/internal/webhook"
)

const (
	apiKeySecurityScheme = "ApiKey"
	openAPIMediaType     = "application/vnd.oai.openapi+json"
)

type successEnvelope[T any] struct {
	Content T      `json:"content,omitempty"`
	JobID   string `json:"job_id,omitempty"`
}

type errorEnvelope struct {
	Error   string `json:"error"`
	Content any    `json:"content,omitempty"`
	JobID   string `json:"job_id,omitempty"`
}

type composeProject struct {
	ID          string `json:"ID,omitempty"`
	Name        string `json:"Name"`
	Status      string `json:"Status"`
	ConfigFiles string `json:"ConfigFiles,omitempty"`
	Reason      string `json:"Reason,omitempty"`
}

type composeContainer struct {
	ID       string            `json:"ID"`
	Name     string            `json:"Name"`
	Image    string            `json:"Image"`
	Project  string            `json:"Project"`
	Service  string            `json:"Service"`
	State    string            `json:"State"`
	Status   string            `json:"Status"`
	Health   string            `json:"Health,omitempty"`
	ExitCode int               `json:"ExitCode"`
	Labels   map[string]string `json:"Labels,omitempty"`
	Networks []string          `json:"Networks,omitempty"`
}

type swarmService struct {
	ID   string `json:"ID"`
	Spec struct {
		Name   string            `json:"Name"`
		Labels map[string]string `json:"Labels,omitempty"`
	} `json:"Spec"`
}

type schemaBuilder struct {
	components *openapi3.Components
}

func newSchemaBuilder() *schemaBuilder {
	components := openapi3.NewComponents()
	components.Schemas = make(openapi3.Schemas)
	components.SecuritySchemes = make(openapi3.SecuritySchemes)

	return &schemaBuilder{
		components: &components,
	}
}

func schemaFor[T any](builder *schemaBuilder, name string) (*openapi3.SchemaRef, error) {
	if existing := builder.components.Schemas[name]; existing != nil {
		return openapi3.NewSchemaRef("#/components/schemas/"+name, existing.Value), nil
	}

	generator := openapi3gen.NewGenerator(
		openapi3gen.CreateComponentSchemas(openapi3gen.ExportComponentSchemasOptions{
			ExportComponentSchemas: true,
			ExportTopLevelSchema:   true,
			ExportGenerics:         true,
		}),
		openapi3gen.CreateTypeNameGenerator(componentTypeName),
	)

	schema, err := generator.GenerateSchemaRef(reflect.TypeFor[T]())
	if err != nil {
		return nil, fmt.Errorf("generate %s schema: %w", name, err)
	}

	for _, generatedSchema := range generator.Types {
		generatedName := strings.TrimPrefix(generatedSchema.Ref, "#/components/schemas/")
		if generatedName == generatedSchema.Ref {
			generatedSchema.Ref = ""
		} else if generatedSchema.Value != nil {
			builder.components.Schemas[generatedName] = &openapi3.SchemaRef{Value: generatedSchema.Value}
		}
	}

	if generatedName, ok := strings.CutPrefix(schema.Ref, "#/components/schemas/"); ok {
		generatedSchema := builder.components.Schemas[generatedName]
		if generatedSchema == nil || generatedSchema.Value == nil {
			return nil, fmt.Errorf("generated %s component schema is missing", name)
		}

		delete(builder.components.Schemas, generatedName)
		builder.components.Schemas[name] = generatedSchema
	} else {
		builder.components.Schemas[name] = schema
	}

	return openapi3.NewSchemaRef("#/components/schemas/"+name, builder.components.Schemas[name].Value), nil
}

func componentTypeName(t reflect.Type) string {
	name := t.Name()
	if name == "" {
		return ""
	}

	if packagePath := t.PkgPath(); packagePath != "" {
		name = packagePath + "." + name
	}

	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			return r
		default:
			return '_'
		}
	}, name)
}

func jsonResponseFor[T any](builder *schemaBuilder, name, description string) (*openapi3.ResponseRef, error) {
	schema, err := schemaFor[T](builder, name)
	if err != nil {
		return nil, err
	}

	return &openapi3.ResponseRef{
		Value: openapi3.NewResponse().
			WithDescription(description).
			WithJSONSchemaRef(schema),
	}, nil
}

func jsonRequestFor[T any](builder *schemaBuilder, name, description string) (*openapi3.RequestBodyRef, error) {
	schema, err := schemaFor[T](builder, name)
	if err != nil {
		return nil, err
	}

	return &openapi3.RequestBodyRef{
		Value: openapi3.NewRequestBody().
			WithDescription(description).
			WithRequired(true).
			WithJSONSchemaRef(schema),
	}, nil
}

func documentationVersion(version string) string {
	if strings.HasPrefix(version, "dev") {
		return "next"
	}

	major, remainder, _ := strings.Cut(version, ".")
	minor, _, _ := strings.Cut(remainder, ".")

	return major + "." + minor
}

// buildOpenAPIDocument generates an OpenAPI document for the given routes and components, returning the document,
// its JSON representation, and any error encountered.
func buildOpenAPIDocument(routes []Route, components *openapi3.Components) (*openapi3.T, []byte, error) {
	documentComponents := openapi3.NewComponents()
	documentComponents.Schemas = maps.Clone(components.Schemas)
	documentComponents.SecuritySchemes = make(openapi3.SecuritySchemes)
	addReferencedSecuritySchemes(&documentComponents, routes)

	version := documentationVersion(app.Version)

	document := &openapi3.T{
		OpenAPI: "3.2.0",
		Info: &openapi3.Info{
			Title:       "Doco-CD API Documentation",
			Version:     app.Version,
			Description: openAPIDescription(routes),
			Contact: &openapi3.Contact{
				Name: "Doco-CD",
				URL:  "https://doco.cd/" + version + "/",
			},
			License: &openapi3.License{
				Name: "License",
				URL:  "https://doco.cd/" + version + "/License/",
			},
		},
		ExternalDocs: openAPIExternalDocs(routes),
		Paths:        openapi3.NewPaths(),
		Components:   &documentComponents,
	}

	operationIDs := make(map[string]string)
	referencedTags := set.New[string]()

	for _, route := range routes {
		for i := range route.Operations {
			metadata := &route.Operations[i]
			if previous, ok := operationIDs[metadata.Operation.OperationID]; ok {
				return nil, nil, fmt.Errorf(
					"duplicate OpenAPI operation ID %q for %s and %s",
					metadata.Operation.OperationID,
					previous,
					route.Pattern,
				)
			}

			operationIDs[metadata.Operation.OperationID] = route.Pattern
			document.AddOperation(route.Pattern, metadata.Method, metadata.Operation)

			for _, tag := range metadata.Operation.Tags {
				referencedTags.Add(tag)
			}
		}
	}

	for _, tag := range []string{"Health", "Runs", "Scheduled jobs", "Projects", "Stacks", "Polling", "Storage", "Sync windows", "Webhooks"} {
		if referencedTags.Contains(tag) {
			document.Tags = append(document.Tags, &openapi3.Tag{
				Name:        tag,
				Description: tagDescription(tag),
			})
		}
	}

	if err := document.Validate(context.Background(), openapi3.IsOpenAPI32OrLater()); err != nil {
		return nil, nil, fmt.Errorf("validate OpenAPI document: %w", err)
	}

	data, err := document.MarshalJSON()
	if err != nil {
		return nil, nil, fmt.Errorf("marshal OpenAPI document: %w", err)
	}

	return document, data, nil
}

// openAPIDescription generates a description for the OpenAPI document based on the provided routes,
// indicating whether REST or Webhook APIs are present and their authentication requirements.
func openAPIDescription(routes []Route) string {
	var hasREST, hasWebhooks bool

	for _, route := range routes {
		switch route.Root {
		case HealthPath, APIPath:
			hasREST = true
		case WebhookPath:
			hasWebhooks = true
		}
	}

	switch {
	case hasREST && !hasWebhooks:
		return `
## REST API

Authenticated routes require a key configured through ` + "`API_KEYS` or `API_KEYS_FILE`" + `.

All supported routes are documented even when currently disabled.`
	case hasWebhooks && !hasREST:
		return `
## Webhook API

Configure WEBHOOK_SECRET or GITLAB_WEBHOOK_SIGNING_TOKEN (or their _FILE variants).
When the signing token is set, GitLab requests require webhook-id, webhook-timestamp and webhook-signature instead of X-Gitlab-Token.

All supported routes are documented even when currently disabled.`
	default:
		return `
## API

Authenticated REST routes require a key configured through ` + "`API_KEYS` or `API_KEYS_FILE`" + `.

Webhook routes require WEBHOOK_SECRET or GITLAB_WEBHOOK_SIGNING_TOKEN (or their _FILE variants).

All supported routes are documented even when disabled in the current process.`
	}
}

// openAPIExternalDocs generates an ExternalDocs object for the OpenAPI document based on the provided routes,
// linking to the appropriate documentation for REST or Webhook APIs.
func openAPIExternalDocs(routes []Route) *openapi3.ExternalDocs {
	var hasREST, hasWebhooks bool

	for _, route := range routes {
		switch route.Root {
		case HealthPath, APIPath:
			hasREST = true
		case WebhookPath:
			hasWebhooks = true
		}
	}

	switch {
	case hasREST && !hasWebhooks:
		return &openapi3.ExternalDocs{
			URL:         DocsWebhookPath,
			Description: "Webhook API documentation",
		}
	case hasWebhooks && !hasREST:
		return &openapi3.ExternalDocs{
			URL:         DocsPath,
			Description: "REST API documentation",
		}
	default:
		return nil
	}
}

func tagDescription(tag string) string {
	switch tag {
	case "Health":
		return "Health check and status endpoints"
	case "Runs":
		return "Deployment run management and history"
	case "Scheduled jobs":
		return "Scheduled container and service operations"
	case "Projects":
		return "Docker Compose project management"
	case "Stacks":
		return "Docker Swarm stack and service management"
	case "Polling":
		return "Repository polling operations"
	case "Storage":
		return "Git mirror and artifact storage maintenance"
	case "Sync windows":
		return "Sync windows that allow or defer deployments"
	case "Webhooks":
		return "Webhook receivers for Git providers and container registries"
	default:
		return ""
	}
}

// addReferencedSecuritySchemes adds security schemes to the OpenAPI components
// based on the referenced security requirements in the provided routes.
func addReferencedSecuritySchemes(components *openapi3.Components, routes []Route) {
	referenced := set.New[string]()

	for _, route := range routes {
		for _, metadata := range route.Operations {
			if metadata.Operation.Security == nil {
				continue
			}

			for _, requirement := range *metadata.Operation.Security {
				for name := range requirement {
					referenced.Add(name)
				}
			}
		}
	}

	if referenced.Contains(apiKeySecurityScheme) {
		components.SecuritySchemes[apiKeySecurityScheme] = &openapi3.SecuritySchemeRef{
			Value: openapi3.NewSecurityScheme().
				WithType("apiKey").
				WithIn("header").
				WithName(restapi.KeyHeader).
				WithDescription("API key configured with `API_KEYS` or `API_KEYS_FILE`."),
		}
	}

	for name, header := range map[string]string{ // #nosec G101 -- these are HTTP header names, not credentials.
		"GitHubSignature":  webhook.ScmProviderSecurityHeaders[webhook.Github],
		"GitLabToken":      webhook.ScmProviderSecurityHeaders[webhook.Gitlab],
		"GitLabSignature":  webhook.GitLabSignatureHeader,
		"GiteaSignature":   webhook.ScmProviderSecurityHeaders[webhook.Gitea],
		"GogsSignature":    webhook.ScmProviderSecurityHeaders[webhook.Gogs],
		"ForgejoSignature": webhook.ScmProviderSecurityHeaders[webhook.Forgejo],
		"OCISignature":     webhook.ScmProviderSecurityHeaders[webhook.OCIRegistry],
	} {
		if !referenced.Contains(name) {
			continue
		}

		components.SecuritySchemes[name] = &openapi3.SecuritySchemeRef{
			Value: openapi3.NewSecurityScheme().
				WithType("apiKey").
				WithIn("header").
				WithName(header).
				WithDescription("Provider-specific webhook secret."),
		}
	}
}

func operation(method, id, summary string, tags []string, parameters openapi3.Parameters, request *openapi3.RequestBodyRef, responses *openapi3.Responses, security *openapi3.SecurityRequirements) Operation {
	return Operation{
		Method: method,
		Operation: &openapi3.Operation{
			OperationID: id,
			Summary:     summary,
			Description: summary + ".",
			Tags:        tags,
			Parameters:  parameters,
			RequestBody: request,
			Responses:   responses,
			Security:    security,
		},
	}
}

func responses(entries map[int]*openapi3.ResponseRef) *openapi3.Responses {
	result := openapi3.NewResponsesWithCapacity(len(entries))
	for status, response := range entries {
		result.Set(strconv.Itoa(status), response)
	}

	return result
}

func standardResponses(builder *schemaBuilder, success map[int]*openapi3.ResponseRef, statuses ...int) (map[int]*openapi3.ResponseRef, error) {
	result := make(map[int]*openapi3.ResponseRef, len(success)+len(statuses))
	maps.Copy(result, success)

	errorResponse, err := jsonResponseFor[errorEnvelope](builder, "ErrorResponse", "Error response.")
	if err != nil {
		return nil, err
	}

	for _, status := range statuses {
		result[status] = errorResponse
	}

	return result, nil
}

func apiSecurity() *openapi3.SecurityRequirements {
	security := openapi3.SecurityRequirements{
		openapi3.SecurityRequirement{apiKeySecurityScheme: {}},
	}

	return &security
}

func webhookEnabled(config *app.Config) bool {
	return config.WebhookSecret != "" || len(config.GitLabWebhookSigningKey) > 0
}

func webhookSecurity() *openapi3.SecurityRequirements {
	security := openapi3.SecurityRequirements{
		{"GitHubSignature": {}},
		{"GitLabToken": {}},
		{"GitLabSignature": {}},
		{"GiteaSignature": {}},
		{"GogsSignature": {}},
		{"ForgejoSignature": {}},
		{"OCISignature": {}},
	}

	return &security
}

func pathParameter(name, description string, values ...any) *openapi3.ParameterRef {
	schema := openapi3.NewStringSchema()
	if len(values) > 0 {
		schema.WithEnum(values...)
	}

	return &openapi3.ParameterRef{Value: openapi3.NewPathParameter(name).WithDescription(description).WithSchema(schema)}
}

func queryStringParameter(name, description string, values ...any) *openapi3.ParameterRef {
	schema := openapi3.NewStringSchema()
	if len(values) > 0 {
		schema.WithEnum(values...)
	}

	return &openapi3.ParameterRef{Value: openapi3.NewQueryParameter(name).WithDescription(description).WithSchema(schema)}
}

func queryBoolParameter(name, description string, defaultValue bool) *openapi3.ParameterRef {
	return &openapi3.ParameterRef{
		Value: openapi3.NewQueryParameter(name).
			WithDescription(description).
			WithSchema(openapi3.NewBoolSchema().WithDefault(defaultValue)),
	}
}

func queryIntParameter(name, description string, defaultValue int, minimum, maximum float64) *openapi3.ParameterRef {
	schema := openapi3.NewIntegerSchema().WithDefault(defaultValue).WithMin(minimum)
	if maximum > 0 {
		schema.WithMax(maximum)
	}

	return &openapi3.ParameterRef{
		Value: openapi3.NewQueryParameter(name).
			WithDescription(description).
			WithSchema(schema),
	}
}

func queryInt64Parameter(name, description string, defaultValue int64, minimum float64) *openapi3.ParameterRef {
	return &openapi3.ParameterRef{
		Value: openapi3.NewQueryParameter(name).
			WithDescription(description).
			WithSchema(openapi3.NewInt64Schema().WithDefault(defaultValue).WithMin(minimum)),
	}
}

func contextParameter() *openapi3.ParameterRef {
	return queryStringParameter("context", "Docker context name. Defaults to the default Docker context.")
}

func actionHandler(handler http.HandlerFunc, action string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("action", action)
		handler(w, r)
	})
}

func webhookParameters(includeTarget bool) openapi3.Parameters {
	parameters := openapi3.Parameters{
		queryBoolParameter("wait", "Wait for deployment completion. Invalid values are treated as false.", false),
	}
	if includeTarget {
		parameters = append(parameters, pathParameter("customTarget", "Custom deployment configuration target."))
	}

	for _, header := range []string{"webhook-id", "webhook-timestamp"} {
		parameters = append(parameters, &openapi3.ParameterRef{
			Value: openapi3.NewHeaderParameter(header).
				WithDescription("Required for signed GitLab webhooks.").
				WithSchema(openapi3.NewStringSchema()),
		})
	}

	for _, header := range []string{
		webhook.ScmProviderEventHeaders[webhook.Github],
		webhook.ScmProviderEventHeaders[webhook.Gitlab],
		webhook.ScmProviderEventHeaders[webhook.Gitea],
		webhook.ScmProviderEventHeaders[webhook.Gogs],
		webhook.ScmProviderEventHeaders[webhook.Forgejo],
		webhook.ScmProviderEventHeaders[webhook.OCIRegistry],
	} {
		parameters = append(parameters, &openapi3.ParameterRef{
			Value: openapi3.NewHeaderParameter(header).
				WithDescription("Provider-specific webhook event header.").
				WithSchema(openapi3.NewStringSchema()),
		})
	}

	return parameters
}

func createRouteCatalog(h *Handler, mounts Mounts, builder *schemaBuilder) ([]Route, error) {
	stringResponse, err := jsonResponseFor[successEnvelope[string]](builder, "StringResponse", "Successful operation.")
	if err != nil {
		return nil, err
	}

	runResponse, err := jsonResponseFor[successEnvelope[controlplane.Run]](builder, "RunResponse", "Tracked deployment run.")
	if err != nil {
		return nil, err
	}

	runsResponse, err := jsonResponseFor[successEnvelope[[]controlplane.Run]](builder, "RunsResponse", "Tracked deployment runs.")
	if err != nil {
		return nil, err
	}

	jobsResponse, err := jsonResponseFor[successEnvelope[[]controlplane.ScheduledJobInfo]](builder, "ScheduledJobsResponse", "Scheduled jobs, including the most recently started tracked run or null when unavailable.")
	if err != nil {
		return nil, err
	}

	projectsResponse, err := jsonResponseFor[successEnvelope[[]composeProject]](builder, "ComposeProjectsResponse", "Compose projects.")
	if err != nil {
		return nil, err
	}

	containersResponse, err := jsonResponseFor[successEnvelope[[]composeContainer]](builder, "ComposeContainersResponse", "Compose project containers.")
	if err != nil {
		return nil, err
	}

	stacksResponse, err := jsonResponseFor[successEnvelope[map[string][]swarmService]](builder, "SwarmStacksResponse", "Swarm stacks and services.")
	if err != nil {
		return nil, err
	}

	servicesResponse, err := jsonResponseFor[successEnvelope[[]swarmService]](builder, "SwarmServicesResponse", "Swarm stack services.")
	if err != nil {
		return nil, err
	}

	syncWindowsResponse, err := jsonResponseFor[successEnvelope[syncwindow.Report]](builder, "SyncWindowsResponse", "Sync windows and, if a target is given, the decision for it.")
	if err != nil {
		return nil, err
	}

	pollRequest, err := jsonRequestFor[[]poll.Config](builder, "PollConfigs", "Poll configurations to run.")
	if err != nil {
		return nil, err
	}

	if err = customizePollSchema(builder.components.Schemas[componentTypeName(reflect.TypeFor[poll.Config]())]); err != nil {
		return nil, err
	}

	deployment := builder.components.Schemas[componentTypeName(reflect.TypeFor[deploy.Config]())]
	if deployment == nil || deployment.Value == nil {
		return nil, errors.New("generated deployment configuration schema is missing")
	}

	deployment.Value.Properties["pause"] = &openapi3.SchemaRef{Value: &openapi3.Schema{
		Type:        &openapi3.Types{openapi3.TypeBoolean},
		Default:     false,
		Description: "Freeze deployment updates without stopping workloads. Last-deployed recovery still requires reconciliation.enabled.",
	}}

	retrySchema := builder.components.Schemas[componentTypeName(reflect.TypeFor[deploy.RetryConfig]())]
	if retrySchema == nil || retrySchema.Value == nil {
		return nil, errors.New("generated deployment retry schema is missing")
	}

	retrySchema.Value.Properties["limit"] = &openapi3.SchemaRef{Value: &openapi3.Schema{
		Description: "Automatic retries after the initial failure. Omitted or null means unlimited.",
		OneOf: openapi3.SchemaRefs{
			{Value: openapi3.NewIntegerSchema().WithMin(0)},
			{Value: &openapi3.Schema{Type: &openapi3.Types{openapi3.TypeNull}}},
		},
	}}
	retrySchema.Value.Properties["delay"] = &openapi3.SchemaRef{Value: &openapi3.Schema{
		Description: "Non-negative retry delay as whole seconds or a Go duration string. Defaults to zero.",
		OneOf: openapi3.SchemaRefs{
			{Value: openapi3.NewIntegerSchema().WithMin(0)},
			{Value: openapi3.NewStringSchema()},
		},
	}}

	if err = customizeRunSchema(builder.components.Schemas[componentTypeName(reflect.TypeFor[controlplane.Run]())]); err != nil {
		return nil, err
	}

	if err = customizeScheduledJobSchema(builder.components.Schemas[componentTypeName(reflect.TypeFor[controlplane.ScheduledJobInfo]())]); err != nil {
		return nil, err
	}

	githubPayload, err := schemaFor[webhook.GithubPushPayload](builder, "GitHubPushPayload")
	if err != nil {
		return nil, err
	}

	gitlabPayload, err := schemaFor[webhook.GitlabPushPayload](builder, "GitLabPushPayload")
	if err != nil {
		return nil, err
	}

	ociPayload, err := schemaFor[webhook.OCIArtifactPayload](builder, "OCIArtifactPayload")
	if err != nil {
		return nil, err
	}

	webhookPayload := &openapi3.SchemaRef{
		Value: &openapi3.Schema{
			OneOf: openapi3.SchemaRefs{githubPayload, gitlabPayload, ociPayload},
		},
	}
	builder.components.Schemas["WebhookPayload"] = webhookPayload
	webhookRequest := &openapi3.RequestBodyRef{
		Value: openapi3.NewRequestBody().
			WithDescription("Git provider push payload or OCI artifact payload. See GitHubPushPayload, GitLabPushPayload, or OCIArtifactPayload schemas for details on each provider's event structure.").
			WithRequired(true).
			WithJSONSchemaRef(openapi3.NewSchemaRef("#/components/schemas/WebhookPayload", webhookPayload.Value)),
	}

	restEnabled := func(config *app.Config) bool { return len(config.APIKeys) > 0 }
	mcpEnabled := func(config *app.Config) bool { return config.McpEnabled && len(config.APIKeys) > 0 }
	alwaysEnabled := func(*app.Config) bool { return true }

	healthResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{http.StatusOK: stringResponse}, http.StatusServiceUnavailable)
	if err != nil {
		return nil, err
	}

	listRunsResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{http.StatusOK: runsResponse}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	getRunResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{http.StatusOK: runResponse}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	listJobsResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{http.StatusOK: jobsResponse}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusInternalServerError, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	triggerResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{
		http.StatusOK:       stringResponse,
		http.StatusAccepted: stringResponse,
	}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	listProjectsResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{http.StatusOK: projectsResponse}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	getProjectResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{http.StatusOK: containersResponse}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	mutationResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{http.StatusOK: stringResponse}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	listStacksResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{http.StatusOK: stacksResponse}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	getStackResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{http.StatusOK: servicesResponse}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	syncWindowsResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{http.StatusOK: syncWindowsResponse}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	pollResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{
		http.StatusOK:       stringResponse,
		http.StatusAccepted: stringResponse,
	}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusRequestEntityTooLarge, http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	compactResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{
		http.StatusOK:       runResponse,
		http.StatusAccepted: stringResponse,
	}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	webhookResponses, err := standardResponses(builder, map[int]*openapi3.ResponseRef{
		http.StatusCreated:  stringResponse,
		http.StatusAccepted: stringResponse,
	}, http.StatusBadRequest, http.StatusUnauthorized, http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusMethodNotAllowed)
	if err != nil {
		return nil, err
	}

	apiAuth := apiSecurity()
	webhookAuth := webhookSecurity()
	timeout := queryIntParameter("timeout", "Operation timeout in seconds.", controlplane.DefaultProjectActionTimeout, 1, float64(controlplane.MaxProjectActionTimeout))

	routes := []Route{
		{
			Pattern: HealthPath,
			Handler: http.HandlerFunc(h.HealthCheckHandler),
			Enabled: alwaysEnabled,
			Root:    HealthPath,
			Operations: []Operation{
				operation(http.MethodGet, "getHealth", "Check application health", []string{"Health"}, nil, nil, responses(healthResponses), nil),
			},
		},
		{
			Pattern: APIPath + "/runs",
			Handler: http.HandlerFunc(h.GetDeploymentRunsHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodGet, "listDeploymentRuns", "List deployment runs", []string{"Runs"}, openapi3.Parameters{
					queryIntParameter("limit", "Maximum number of runs.", 50, 1, 200),
					queryStringParameter("status", "Run status filter.", "accepted", "running", "succeeded", "failed", "skipped"),
					queryStringParameter("trigger", "Run trigger filter.", "webhook", "poll", "scheduled_job", "mirror_compaction"),
				}, nil, responses(listRunsResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/run/{jobID}",
			Handler: http.HandlerFunc(h.GetDeploymentRunHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodGet, "getDeploymentRun", "Get a deployment run", []string{"Runs"}, openapi3.Parameters{
					pathParameter("jobID", "Tracked job identifier."),
				}, nil, responses(getRunResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/jobs",
			Handler: http.HandlerFunc(h.GetScheduledJobsHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodGet, "listScheduledJobs", "List scheduled jobs", []string{"Scheduled jobs"}, openapi3.Parameters{
					contextParameter(),
					queryStringParameter("stack", "Optional stack or project filter."),
				}, nil, responses(listJobsResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/job/{jobName}/run",
			Handler: http.HandlerFunc(h.TriggerScheduledJobHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodPost, "triggerScheduledJob", "Trigger a scheduled job", []string{"Scheduled jobs"}, openapi3.Parameters{
					pathParameter("jobName", "Scheduled container or service name."),
					contextParameter(),
					queryStringParameter("stack", "Optional stack or project used to disambiguate the job."),
					queryBoolParameter("wait", "Wait for the job to finish.", true),
				}, nil, responses(triggerResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/projects",
			Handler: http.HandlerFunc(h.GetProjectsApiHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodGet, "listComposeProjects", "List Compose projects", []string{"Projects"}, openapi3.Parameters{
					contextParameter(),
					queryBoolParameter("all", "Include inactive projects.", false),
				}, nil, responses(listProjectsResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/project/{projectName}",
			Handler: http.HandlerFunc(h.ProjectApiHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodGet, "getComposeProject", "Get a Compose project", []string{"Projects"}, openapi3.Parameters{
					pathParameter("projectName", "Compose project name."),
					contextParameter(),
				}, nil, responses(getProjectResponses), apiAuth),
				operation(http.MethodDelete, "deleteComposeProject", "Remove a Compose project", []string{"Projects"}, openapi3.Parameters{
					pathParameter("projectName", "Compose project name."),
					contextParameter(),
					timeout,
					queryBoolParameter("volumes", "Remove associated volumes.", true),
					queryBoolParameter("images", "Remove associated images.", true),
				}, nil, responses(mutationResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/project/{projectName}/start",
			Handler: actionHandler(h.ProjectActionApiHandler, "start"),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodPost, string(opStartComposeProject), "Start a Compose project", []string{"Projects"}, openapi3.Parameters{
					pathParameter("projectName", "Compose project name."),
					contextParameter(),
					timeout,
				}, nil, responses(mutationResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/project/{projectName}/stop",
			Handler: actionHandler(h.ProjectActionApiHandler, "stop"),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodPost, string(opStopComposeProject), "Stop a Compose project", []string{"Projects"}, openapi3.Parameters{
					pathParameter("projectName", "Compose project name."),
					contextParameter(),
					timeout,
				}, nil, responses(mutationResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/project/{projectName}/restart",
			Handler: actionHandler(h.ProjectActionApiHandler, "restart"),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodPost, string(opRestartComposeProject), "Restart a Compose project", []string{"Projects"}, openapi3.Parameters{
					pathParameter("projectName", "Compose project name."),
					contextParameter(),
					timeout,
				}, nil, responses(mutationResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/project/{projectName}/recreate",
			Handler: actionHandler(h.ProjectActionApiHandler, "recreate"),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodPost, string(opRecreateComposeProject), "Recreate a Compose project or service", []string{"Projects"}, openapi3.Parameters{
					pathParameter("projectName", "Compose project name."),
					contextParameter(),
					timeout,
					queryStringParameter("service", "Optional service name."),
				}, nil, responses(mutationResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/stacks",
			Handler: http.HandlerFunc(h.GetStacksApiHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodGet, "listSwarmStacks", "List Swarm stacks", []string{"Stacks"}, openapi3.Parameters{
					contextParameter(),
				}, nil, responses(listStacksResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/stack/{stackName}",
			Handler: http.HandlerFunc(h.StackApiHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodGet, "getSwarmStack", "Get a Swarm stack", []string{"Stacks"}, openapi3.Parameters{
					pathParameter("stackName", "Swarm stack name."),
					contextParameter(),
				}, nil, responses(getStackResponses), apiAuth),
				operation(http.MethodDelete, "deleteSwarmStack", "Remove a Swarm stack", []string{"Stacks"}, openapi3.Parameters{
					pathParameter("stackName", "Swarm stack name."),
					contextParameter(),
				}, nil, responses(mutationResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/stack/{stackName}/scale",
			Handler: actionHandler(h.StackActionApiHandler, "scale"),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodPost, string(opScaleSwarmStack), "Scale a Swarm stack or service", []string{"Stacks"}, openapi3.Parameters{
					pathParameter("stackName", "Swarm stack name."),
					contextParameter(),
					queryStringParameter("service", "Optional service name."),
					{Value: openapi3.NewQueryParameter("replicas").
						WithDescription("Non-negative replica count.").
						WithRequired(true).
						WithSchema(openapi3.NewIntegerSchema().WithMin(0))},
					queryBoolParameter("wait", "Wait for services to become ready after scaling.", true),
				}, nil, responses(mutationResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/stack/{stackName}/restart",
			Handler: actionHandler(h.StackActionApiHandler, "restart"),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodPost, string(opRestartSwarmStack), "Restart a Swarm stack or service", []string{"Stacks"}, openapi3.Parameters{
					pathParameter("stackName", "Swarm stack name."),
					contextParameter(),
					queryStringParameter("service", "Optional service name."),
				}, nil, responses(mutationResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/stack/{stackName}/run",
			Handler: actionHandler(h.StackActionApiHandler, "run"),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodPost, string(opRunSwarmStackJobs), "Trigger jobs in a Swarm stack", []string{"Stacks"}, openapi3.Parameters{
					pathParameter("stackName", "Swarm stack name."),
					contextParameter(),
					queryStringParameter("service", "Optional service name."),
				}, nil, responses(mutationResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/poll/run",
			Handler: http.HandlerFunc(h.TriggerPollHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodPost, "triggerPoll", "Trigger poll configurations", []string{"Polling"}, openapi3.Parameters{
					queryBoolParameter("wait", "Wait for polling deployments to finish.", true),
				}, pollRequest, responses(pollResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/storage/compact",
			Handler: http.HandlerFunc(h.CompactMirrorsHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodPost, "compactMirrors", "Compact Git mirrors", []string{"Storage"}, openapi3.Parameters{
					queryStringParameter("repository", "Only compact the mirrors of this repository, e.g. github.com/acme/app. Defaults to all mirrors."),
					queryStringParameter("mode", "Compaction mode. repack re-encodes all objects and needs several times the mirror size in memory; copy only concatenates the packfiles.",
						string(git.MirrorCompactionRepack), string(git.MirrorCompactionCopy)),
					queryInt64Parameter("max_size", "Size in bytes above which repack skips a mirror. 0 disables the limit.", controlplane.DefaultMirrorCompactionMaxSize, 0),
					queryBoolParameter("wait", "Wait for the compaction to finish and respond with the run.", false),
				}, nil, responses(compactResponses), apiAuth),
			},
		},
		{
			Pattern: APIPath + "/sync-windows",
			Handler: http.HandlerFunc(h.GetSyncWindowsHandler),
			Enabled: restEnabled,
			Root:    APIPath,
			Operations: []Operation{
				operation(http.MethodGet, "listSyncWindows", "List sync windows", []string{"Sync windows"}, openapi3.Parameters{
					queryStringParameter("repository", "Repository or artifact name to evaluate, e.g. github.com/acme/app."),
					queryStringParameter("deployment", "Deployment (stack or project) name to evaluate."),
					queryStringParameter("context", "Docker context name to evaluate. Defaults to the default Docker context."),
					queryStringParameter("origin", "Origin of the evaluated deployment.", string(syncwindow.OriginAutomatic), string(syncwindow.OriginManual)),
				}, nil, responses(syncWindowsResponses), apiAuth),
			},
		},
		{
			Pattern:    "POST " + MCPPath,
			Handler:    mounts.MCP,
			Enabled:    mcpEnabled,
			Root:       MCPPath,
			Operations: nil,
		},
		{
			Pattern: WebhookPath,
			Handler: mounts.Webhook,
			Enabled: webhookEnabled,
			Root:    WebhookPath,
			Operations: []Operation{
				operation(http.MethodPost, "receiveWebhook", "Receive a deployment webhook", []string{"Webhooks"},
					webhookParameters(false), webhookRequest, responses(webhookResponses), webhookAuth),
			},
		},
		{
			Pattern: WebhookPath + "/{customTarget}",
			Handler: mounts.Webhook,
			Enabled: webhookEnabled,
			Root:    WebhookPath,
			Operations: []Operation{
				operation(http.MethodPost, "receiveTargetedWebhook", "Receive a targeted deployment webhook", []string{"Webhooks"},
					webhookParameters(true), webhookRequest, responses(webhookResponses), webhookAuth),
			},
		},
	}

	forbiddenResponse, err := jsonResponseFor[errorEnvelope](builder, "ErrorResponse", "Insufficient API key permissions.")
	if err != nil {
		return nil, err
	}

	for _, route := range routes {
		if route.Root != APIPath {
			continue
		}

		for _, metadata := range route.Operations {
			permission := permissionForOperation(apiOperation(metadata.Operation.OperationID))
			if permission == "" {
				return nil, fmt.Errorf("unclassified API operation %q", metadata.Operation.OperationID)
			}

			role, ok := restapi.MinimumRole(permission)
			if !ok {
				return nil, fmt.Errorf("permission %q is not granted by any API key role", permission)
			}

			metadata.Operation.Description += "\n\nRequired API key permission: `" + string(permission) + "` (minimum role: `" + string(role) + "`)."
			metadata.Operation.Responses.Set(strconv.Itoa(http.StatusForbidden), forbiddenResponse)
		}
	}

	return routes, nil
}

func customizePollSchema(schema *openapi3.SchemaRef) error {
	if schema == nil || schema.Value == nil {
		return errors.New("generated poll configuration schema is missing")
	}

	schema.Value.Required = append(schema.Value.Required, "url")
	sourceSchema := openapi3.NewStringSchema().WithEnum("git", "oci").WithDefault("git")
	sourceSchema.Description = "Source backend."
	schema.Value.Properties["source"] = &openapi3.SchemaRef{Value: sourceSchema}

	schema.Value.Properties["interval"] = &openapi3.SchemaRef{
		Value: &openapi3.Schema{
			Description: "Polling interval as whole seconds or a Go duration string; ignored for API-triggered runs.",
			OneOf: openapi3.SchemaRefs{
				{Value: openapi3.NewIntegerSchema().WithMin(0)},
				{Value: openapi3.NewStringSchema()},
			},
			Default: "180s",
		},
	}
	scheduleSchema := openapi3.NewStringSchema()
	scheduleSchema.Description = "Cron expression (5-field or descriptor such as @hourly) evaluated in the doco-cd timezone; mutually exclusive with interval and ignored for API-triggered runs."
	schema.Value.Properties["schedule"] = &openapi3.SchemaRef{Value: scheduleSchema}

	notifySchema := openapi3.NewIntegerSchema().WithMin(0).WithDefault(0)
	notifySchema.Description = "Number of consecutive failed scheduled runs before a poll failure notification is sent; 0 uses APPRISE_NOTIFY_POLL_FAILURE_THRESHOLD. Ignored for API-triggered runs."
	schema.Value.Properties["notify_after_failures"] = &openapi3.SchemaRef{Value: notifySchema}

	for name, defaultValue := range map[string]bool{"run_once": false, "watch": true} {
		property := schema.Value.Properties[name]
		if property == nil || property.Value == nil {
			return fmt.Errorf("generated poll configuration property %q is missing", name)
		}

		property.Value.Default = defaultValue
	}

	return nil
}

func customizeRunSchema(schema *openapi3.SchemaRef) error {
	if schema == nil || schema.Value == nil {
		return errors.New("generated deployment run schema is missing")
	}

	schema.Value.Properties["trigger"] = &openapi3.SchemaRef{
		Value: openapi3.NewStringSchema().WithEnum("webhook", "poll", "scheduled_job", "mirror_compaction"),
	}
	schema.Value.Properties["status"] = &openapi3.SchemaRef{
		Value: openapi3.NewStringSchema().WithEnum("accepted", "running", "succeeded", "failed", "skipped"),
	}

	return nil
}

func customizeScheduledJobSchema(schema *openapi3.SchemaRef) error {
	if schema == nil || schema.Value == nil || schema.Value.Properties["last_run"] == nil {
		return errors.New("generated scheduled job last-run schema is missing")
	}

	// Keep nullability on the job field rather than on the shared run component.
	// OpenAPI 3.1 and later use a "null" type instead of the removed nullable keyword.
	run := schema.Value.Properties["last_run"]
	schema.Value.Properties["last_run"] = &openapi3.SchemaRef{
		Value: &openapi3.Schema{
			OneOf: openapi3.SchemaRefs{
				run,
				{Value: &openapi3.Schema{Type: &openapi3.Types{openapi3.TypeNull}}},
			},
		},
	}

	if !slices.Contains(schema.Value.Required, "last_run") {
		schema.Value.Required = append(schema.Value.Required, "last_run")
	}

	return nil
}
