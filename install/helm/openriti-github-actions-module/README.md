# OpenChoreo GitHub Actions Module

This external workflow engine module dispatches GitHub `workflow_dispatch` runs and reports their
status, jobs, and logs to OpenChoreo. It supports cancellation and deletion. Events are not
currently supported.

## GitHub App setup

Create a GitHub App and install it on the repository or repositories that OpenChoreo will run.
Grant these repository permissions:

- **Actions: read and write** for dispatch, run status, logs, cancellation, and deletion.
- **Contents: read** so adapter validation can inspect the workflow file.

Keep the App's private key in a PEM file. Install the chart with a Kubernetes Secret containing
`GITHUB_APP_ID`, `GITHUB_INSTALLATION_ID`, and `GITHUB_PRIVATE_KEY`. The chart expects the Secret
to exist in the Workflow Plane namespace and accepts its name through `adapter.secretRefs`.

For GitHub Enterprise Server, set `adapter.apiURL` to its REST API base URL, such as
`https://github.example.com/api/v3`.

## Local adapter smoke test

The repository includes [.github/workflows/openchoreo-github-actions-smoke-test.yml](../../../.github/workflows/openchoreo-github-actions-smoke-test.yml)
and a sample ClusterWorkflow. The test dispatches that workflow, waits for the OpenChoreo
WorkflowRun to succeed, and queries logs from the adapter. The smoke workflow must be committed and
available on the repository's default branch and the ref you select.

For repeated local testing, copy `.env.local.example` to `.env.local` in the repository root and
fill in the GitHub App values and repository target. The script loads this shell-compatible file
automatically. `.env.local` is gitignored; keep the PEM key outside the repository and restrict its
permissions (for example, `chmod 600 ~/.github/openchoreo-app.private-key.pem`). Then run:

```sh
cp .env.local.example .env.local
# Edit .env.local with your values before running.
hack/local-cwe-test.sh --github-actions
```

The script builds and imports the adapter image, creates or updates a Kubernetes Secret in the local
Workflow Plane, installs the chart, registers the `ClusterWorkflowEngine`, dispatches the smoke
workflow, and checks its normalized status and logs. Use `--argo --github-actions` or
`--tekton --github-actions` to run multiple adapter smoke tests in the same cluster. With no engine
selection flags, the script keeps its existing Argo and Tekton behavior.

For GitHub Enterprise Server, set `GITHUB_ACTIONS_API_URL`, for example:

```sh
export GITHUB_ACTIONS_API_URL=https://github.example.com/api/v3
```

The adapter uses a namespace scoped ConfigMap ledger for WorkflowRun UID idempotency. Its ServiceAccount
needs Kubernetes API access in addition to outbound HTTPS access to GitHub.

## Workflow contract

The dispatched workflow must declare the reserved inputs and include both in `run-name`:

```yaml
run-name: OpenChoreo-${{ inputs.openchoreoWorkflowRunUid }}-${{ inputs.openchoreoContentHash }}
on:
  workflow_dispatch:
    inputs:
      openchoreoWorkflowRunUid:
        required: true
        type: string
      openchoreoContentHash:
        required: true
        type: string
```

The adapter supplies these two values. User inputs come from `runTemplate.inputs`, with the
WorkflowRun's `parameters` taking precedence for matching input names.

Set `runTemplate.workflow` to the workflow file name (for example,
`openchoreo-github-actions-smoke-test.yml`) or its numeric GitHub workflow ID. The file name must be
present in `.github/workflows` on the selected ref.
