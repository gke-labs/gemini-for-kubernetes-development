package sandbox

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/clients"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/k8s"
)

// EnsureRecipeSandbox creates (or reuses) the sandbox `factory recipe`
// runs a recipe of its own sandbox in on an issue or a PR
// (recipe.Recipe.OwnSandbox): RecipeSandboxName. A PR's other recipes run
// in its fix sandbox (EnsurePRSandbox), an issue's in the issue's
// (EnsureFixSandbox).
//
// A new one is restored from the warm snapshot only when warm is set (the
// recipe's warm:): restoreFromWarmSnapshot.
func EnsureRecipeSandbox(ctx context.Context, kubeClient *clients.KubernetesClient, namespace, repoName string, number int, recipe string, warm bool, cloneURL, htmlURL, image, diskSize, storageClass, ephemeralStorage string, secrets []SecretMount, envs []EnvVar, user string) (string, error) {
	name := RecipeSandboxName(repoName, number, recipe)
	return ensureTaskSandbox(ctx, kubeClient, namespace, name, "recipe", warm, repoName, cloneURL, htmlURL, image, diskSize, storageClass, ephemeralStorage, secrets, envs, user)
}

// RecipeSandboxName is the sandbox of a credentials: clone recipe on a
// PR, one of its own named after it (review-<repo>-<number>): setup-git
// leaves the token in gh's hosts.yml on the workspace, so a sandbox a
// recipe holding the token ever ran in can no longer promise an agent
// without one. It is not labeled with the PR either, so that no lookup of
// the PR's sandbox (PRFixSandbox) finds it.
func RecipeSandboxName(repoName string, number int, recipe string) string {
	return fmt.Sprintf("%s-%s-%d", recipe, repoName, number)
}

func ensureTaskSandbox(ctx context.Context, kubeClient *clients.KubernetesClient, namespace, name, sandboxType string, warm bool, repoName, cloneURL, htmlURL, image, diskSize, storageClass, ephemeralStorage string, secrets []SecretMount, envs []EnvVar, user string) (string, error) {

	sb, err := kubeClient.DynamicClient.Resource(k8s.SandboxGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		prepareReusedSandbox(ctx, kubeClient, namespace, sb, user, image)
		return name, nil
	}
	if !strings.Contains(err.Error(), "not found") {
		return "", fmt.Errorf("checking sandbox existence: %w", err)
	}

	if diskSize == "" {
		diskSize = "10Gi"
	}

	opt := AgentSandboxOptions{
		DevSandboxOptions: DevSandboxOptions{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				"sandbox.gemini.google.com/type":    sandboxType,
				"factory.gemini.google.com/managed": "true",
				"factory.gemini.google.com/user":    user,
			},
			Annotations: map[string]string{
				"repo":     repoName,
				"cloneURL": cloneURL,
				"htmlURL":  htmlURL,
			},
			Image:                 image,
			Replicas:              1,
			WorkspaceDiskSize:     diskSize,
			WorkspaceStorageClass: storageClass,
			EphemeralStorage:      ephemeralStorage,
			Secrets:               secrets,
			Env:                   envs,
		},
	}

	opt.Annotations = warmAnnotations(warm, opt.Annotations)

	fillEnvResources(&opt.DevSandboxOptions)
	sbObj, svc := NewAgentSandbox(opt)

	if err := createSandbox(ctx, kubeClient, namespace, sbObj, svc); err != nil {
		return "", err
	}

	return name, nil
}
