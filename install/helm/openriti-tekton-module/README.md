# OpenChoreo Tekton Module Helm Chart

This chart installs Tekton Pipelines and an OpenChoreo Workflow Engine adapter.
The adapter accepts `tekton.dev/v1` `PipelineRun` templates and normalizes their
status, TaskRun information, logs, and events for OpenChoreo.

By default, the chart also installs the four sample Tasks in the `default`
namespace. Set `tekton.tasks.namespaces` to the namespaces where OpenChoreo
WorkflowRuns execute, or disable them with `tekton.tasks.enabled: false` when
providing those Tasks separately.

The adapter needs cluster-scoped read/write access to Tekton PipelineRuns and
TaskRuns, and read access to pods, logs, and events in WorkflowRun namespaces.
For local development, build the image with `make docker.build.tekton-module-adapter`.
