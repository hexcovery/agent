package collector

import (
	"context"

	ingestpb "github.com/hexcovery/api/ingest/v1"
)

// Collector is a periodic collector, driven by the Registry's ticker. The
// streaming pieces (file/journald tailers, the K8s event watcher) have their
// own Start/Stop and never implement it.
type Collector interface {
	// Name returns the collector's name (for logging and identification).
	Name() string

	// Collect gathers metrics and sends them to the sink.
	// This is called on a ticker by the registry.
	Collect(ctx context.Context) error
}

// Sink receives collected metrics from collectors.
type Sink interface {
	// Send enqueues a message for export. The caller hands the message over
	// and must not touch it afterwards.
	Send(msg *Message)
}

// Message carries one batch of metrics from a collector to the exporter.
// Exactly one field should be populated per message.
type Message struct {
	Hosts       []*ingestpb.HostMetric
	Disks       []*ingestpb.DiskMetric
	Filesystems []*ingestpb.FilesystemMetric
	Networks    []*ingestpb.NetworkMetric
	Processes   []*ingestpb.ProcessMetric

	// K8s metrics
	K8sNodes      []*ingestpb.K8SNodeMetric
	K8sNamespaces []*ingestpb.K8SNamespaceMetric
	K8sPods       []*ingestpb.K8SPodMetric
	K8sContainers []*ingestpb.K8SContainerMetric
	K8sWorkloads  []*ingestpb.K8SWorkloadMetric
	K8sJobs       []*ingestpb.K8SJobMetric
	K8sCronJobs   []*ingestpb.K8SCronJobMetric
	K8sHPAs       []*ingestpb.K8SHPAMetric
	K8sPVCs       []*ingestpb.K8SPVCMetric
	K8sVolumes    []*ingestpb.K8SVolumeMetric
	K8sEvents     []*ingestpb.K8SEvent

	Logs []*ingestpb.LogEntry

	// Host extras
	SystemdUnits []*ingestpb.SystemdUnitMetric
	Sensors      []*ingestpb.HostSensorMetric
	Smart        []*ingestpb.SmartDeviceMetric
	Raid         []*ingestpb.RaidArrayMetric

	// Expected terminations queued like any metric: the cluster agent's node
	// deletions. A host's own shutdown goes through Exporter.SendLifecycle.
	Lifecycle []*ingestpb.LifecycleEvent
}
