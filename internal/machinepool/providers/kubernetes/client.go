package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
)

type apiClient interface {
	CreateSecret(context.Context, secretObject) (secretObject, error)
	SetSecretOwner(context.Context, objectMeta, ownerReference) error
	InspectSecret(context.Context, string) (secretObject, bool, error)
	DeleteSecret(context.Context, objectMeta) error
	CreatePod(context.Context, podObject) (podObject, error)
	InspectPod(context.Context, string) (podObject, bool, error)
	DeletePod(context.Context, objectMeta) error
	ListPods(context.Context, url.Values) ([]podObject, error)
}

type objectMeta struct {
	Name              string            `json:"name,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	UID               string            `json:"uid,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	DeletionTimestamp string            `json:"deletionTimestamp,omitempty"`
	OwnerReferences   []ownerReference  `json:"ownerReferences,omitempty"`
}

const podDeletionGraceSeconds = 2

type deleteOptions struct {
	GracePeriodSeconds int        `json:"gracePeriodSeconds,omitempty"`
	Preconditions      objectMeta `json:"preconditions"`
}

func (meta objectMeta) preconditions() (objectMeta, error) {
	if meta.Name == "" || meta.UID == "" || meta.ResourceVersion == "" {
		return objectMeta{}, errors.New("kubernetes resource is missing its name, UID or resourceVersion")
	}
	return objectMeta{UID: meta.UID, ResourceVersion: meta.ResourceVersion}, nil
}

type ownerReference struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
}

type secretObject struct {
	Metadata   objectMeta        `json:"metadata"`
	StringData map[string]string `json:"stringData,omitempty"`
}

type podObject struct {
	Metadata objectMeta `json:"metadata"`
	Spec     podSpec    `json:"spec,omitempty"`
	Status   podStatus  `json:"status,omitempty"`
}

type podSpec struct {
	RuntimeClassName             string              `json:"runtimeClassName,omitempty"`
	RestartPolicy                string              `json:"restartPolicy,omitempty"`
	ShareProcessNamespace        bool                `json:"shareProcessNamespace,omitempty"`
	AutomountServiceAccountToken bool                `json:"automountServiceAccountToken"`
	SecurityContext              *podSecurityContext `json:"securityContext,omitempty"`
	Containers                   []containerSpec     `json:"containers,omitempty"`
}

type podSecurityContext struct {
	SeccompProfile *seccompProfile `json:"seccompProfile,omitempty"`
}

type seccompProfile struct {
	Type string `json:"type"`
}

type containerSpec struct {
	Name            string                    `json:"name"`
	Image           string                    `json:"image"`
	Command         []string                  `json:"command,omitempty"`
	EnvFrom         []envFromSource           `json:"envFrom,omitempty"`
	Resources       resourceRequirements      `json:"resources,omitempty"`
	SecurityContext *containerSecurityContext `json:"securityContext,omitempty"`
}

type envFromSource struct {
	SecretRef *secretRef `json:"secretRef,omitempty"`
}

type secretRef struct {
	Name string `json:"name"`
}

type resourceRequirements struct {
	Limits   map[string]string `json:"limits,omitempty"`
	Requests map[string]string `json:"requests,omitempty"`
}

type linuxCapabilities struct {
	Drop []string `json:"drop,omitempty"`
}

type containerSecurityContext struct {
	Capabilities *linuxCapabilities `json:"capabilities,omitempty"`
}

type podStatus struct {
	Phase             string            `json:"phase,omitempty"`
	Reason            string            `json:"reason,omitempty"`
	Message           string            `json:"message,omitempty"`
	Conditions        []podCondition    `json:"conditions,omitempty"`
	ContainerStatuses []containerStatus `json:"containerStatuses,omitempty"`
}

type podCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type containerStatus struct {
	Name  string         `json:"name"`
	State containerState `json:"state"`
}

type containerState struct {
	Waiting    *containerWaitingState    `json:"waiting,omitempty"`
	Terminated *containerTerminatedState `json:"terminated,omitempty"`
}

type containerWaitingState struct {
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

type containerTerminatedState struct {
	ExitCode int    `json:"exitCode"`
	Reason   string `json:"reason,omitempty"`
	Message  string `json:"message,omitempty"`
}

type podList struct {
	Items []podObject `json:"items"`
}

type restClient struct {
	baseURL    string
	namespace  string
	token      string
	httpClient *http.Client
}

func (c *restClient) namespacePath(path string) string {
	return "/api/v1/namespaces/" + c.namespace + path
}

func (c *restClient) CreateSecret(ctx context.Context, secret secretObject) (secretObject, error) {
	var response secretObject
	err := c.do(ctx, http.MethodPost, c.namespacePath("/secrets"), nil, secret, &response)
	return response, err
}

func (c *restClient) SetSecretOwner(ctx context.Context, secret objectMeta, owner ownerReference) error {
	meta, err := secret.preconditions()
	if err != nil {
		return err
	}
	if owner.UID == "" {
		return errors.New("kubernetes pod is missing its UID")
	}
	meta.OwnerReferences = []ownerReference{owner}
	path := c.namespacePath("/secrets/" + url.PathEscape(secret.Name))
	return c.do(ctx, http.MethodPatch, path, nil, secretObject{Metadata: meta}, nil)
}

func (c *restClient) InspectSecret(ctx context.Context, name string) (secretObject, bool, error) {
	var response secretObject
	err := c.do(ctx, http.MethodGet, c.namespacePath("/secrets/"+url.PathEscape(name)), nil, nil, &response)
	if isNotFound(err) {
		return secretObject{}, false, nil
	}
	return response, err == nil, err
}

func (c *restClient) DeleteSecret(ctx context.Context, secret objectMeta) error {
	return c.deleteObject(ctx, "/secrets/", secret, 0)
}

func (c *restClient) CreatePod(ctx context.Context, pod podObject) (podObject, error) {
	var response podObject
	err := c.do(ctx, http.MethodPost, c.namespacePath("/pods"), nil, pod, &response)
	return response, err
}

func (c *restClient) InspectPod(ctx context.Context, name string) (podObject, bool, error) {
	var response podObject
	err := c.do(ctx, http.MethodGet, c.namespacePath("/pods/"+url.PathEscape(name)), nil, nil, &response)
	if isNotFound(err) {
		return podObject{}, false, nil
	}
	return response, err == nil, err
}

func (c *restClient) DeletePod(ctx context.Context, pod objectMeta) error {
	return c.deleteObject(ctx, "/pods/", pod, podDeletionGraceSeconds)
}

func (c *restClient) deleteObject(ctx context.Context, path string, meta objectMeta, graceSeconds int) error {
	preconditions, err := meta.preconditions()
	if err != nil {
		return err
	}
	body := deleteOptions{GracePeriodSeconds: graceSeconds, Preconditions: preconditions}
	err = c.do(ctx, http.MethodDelete, c.namespacePath(path+url.PathEscape(meta.Name)), nil, body, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *restClient) ListPods(ctx context.Context, query url.Values) ([]podObject, error) {
	var response podList
	err := c.do(ctx, http.MethodGet, c.namespacePath("/pods"), query, nil, &response)
	return response.Items, err
}

func (c *restClient) do(
	ctx context.Context,
	method, path string,
	query url.Values,
	body, out any,
) error {
	requestURL := c.baseURL + path
	if len(query) > 0 {
		requestURL += "?" + query.Encode()
	}
	headers := map[string]string{"Authorization": "Bearer " + c.token}
	if method == http.MethodPatch {
		headers["Content-Type"] = "application/merge-patch+json"
	}
	response, err := providers.DoHTTPResponse(
		ctx, c.httpClient, providers.Kubernetes, method, requestURL, headers, body,
	)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		failure := apiError{StatusCode: response.StatusCode}
		_ = json.Unmarshal(response.Body, &failure)
		return providers.WithResponse(failure, response)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(response.Body, out); err != nil {
		return fmt.Errorf("decode kubernetes response: %w", err)
	}
	return nil
}

type apiError struct {
	StatusCode int    `json:"-"`
	Reason     string `json:"reason"`
	Message    string `json:"message"`
}

func (e apiError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("kubernetes API returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("kubernetes API returned HTTP %d: %s", e.StatusCode, e.Message)
}

func isStatus(err error, statusCode int) bool {
	var apiErr apiError
	return errors.As(err, &apiErr) && apiErr.StatusCode == statusCode
}

func isNotFound(err error) bool {
	var apiErr apiError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && apiErr.Reason == "NotFound"
}

func isConflict(err error) bool {
	return isStatus(err, http.StatusConflict)
}
