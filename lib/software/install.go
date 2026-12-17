package software

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloud-barista/cm-grasshopper/dao"
	"github.com/cloud-barista/cm-grasshopper/lib/config"
	"github.com/cloud-barista/cm-grasshopper/lib/ssh"
	"github.com/cloud-barista/cm-grasshopper/pkg/api/rest/common"
	"github.com/cloud-barista/cm-grasshopper/pkg/api/rest/model"
	softwaremodel "github.com/cloud-barista/cm-grasshopper/smdl"
	"github.com/cloud-barista/cm-honeybee/agent/pkg/api/rest/model/onprem/infra"
	honeybee "github.com/cloud-barista/cm-honeybee/server/pkg/api/rest/model"
	"github.com/jollaman999/utils/logger"
)

type Execution struct {
	ExecutionID            string
	MigrationList          *softwaremodel.MigrationList
	MigrationStatusList    []model.SoftwareMigrationStatus
	Target                 model.Target
	SourceConnectionInfoID string
	SourceClient           *ssh.Client
	TargetClient           *ssh.Client
}

// getTumblebugInfra fetches the target infra from cb-tumblebug. Its
// /ns/:nsId/infra/:infraId route is rate-limited (2 req/s) in cb-tumblebug, so it
// must be fetched ONCE per migration and reused for every source server. Fetching
// it per server made multi-server migrations trip the limiter, whose 429 body was
// then silently parsed into an empty node list ("can't find matched target node").
func getTumblebugInfra(nsID, infraID string) (*model.TBInfraInfo, error) {
	data, err := common.GetHTTPRequest("http://"+config.CMGrasshopperConfig.CMGrasshopper.Tumblebug.ServerAddress+
		":"+config.CMGrasshopperConfig.CMGrasshopper.Tumblebug.ServerPort+
		"/tumblebug/ns/"+nsID+"/infra/"+infraID,
		config.CMGrasshopperConfig.CMGrasshopper.Tumblebug.Username, config.CMGrasshopperConfig.CMGrasshopper.Tumblebug.Password)
	if err != nil {
		return nil, err
	}

	var tbInfraInfo model.TBInfraInfo
	if err := json.Unmarshal(data, &tbInfraInfo); err != nil {
		return nil, err
	}

	return &tbInfraInfo, nil
}

// getNodeId resolves the source server's machine id (via cm-honeybee) and matches
// it against the already-fetched target infra's nodes. tbInfraInfo is passed in so
// the rate-limited cb-tumblebug infra call happens only once per migration
// regardless of the number of source servers.
func getNodeId(tbInfraInfo *model.TBInfraInfo, sourceConnectionInfoID string) (string, error) {
	data, err := common.GetHTTPRequest("http://"+config.CMGrasshopperConfig.CMGrasshopper.Honeybee.ServerAddress+
		":"+config.CMGrasshopperConfig.CMGrasshopper.Honeybee.ServerPort+
		"/honeybee/connection_info/"+sourceConnectionInfoID, "", "")
	if err != nil {
		return "", err
	}

	var encryptedConnectionInfo honeybee.ConnectionInfo
	err = json.Unmarshal(data, &encryptedConnectionInfo)
	if err != nil {
		return "", err
	}

	data, err = common.GetHTTPRequest("http://"+config.CMGrasshopperConfig.CMGrasshopper.Honeybee.ServerAddress+
		":"+config.CMGrasshopperConfig.CMGrasshopper.Honeybee.ServerPort+
		"/honeybee/source_group/"+encryptedConnectionInfo.SourceGroupID+
		"/connection_info/"+sourceConnectionInfoID+"/infra", "", "")
	if err != nil {
		return "", err
	}

	var infraInfo infra.Infra
	err = json.Unmarshal(data, &infraInfo)
	if err != nil {
		return "", err
	}

	machineid := infraInfo.Compute.OS.Node.Machineid

	if machineid == "" {
		return "", errors.New("source machine id is empty")
	}

	for _, node := range tbInfraInfo.Node {
		if resolveNodeSourceMachineID(node) == machineid {
			return node.Id, nil
		}
	}

	return "", errors.New("can't find matched target node")
}

// sourceMachineIdsLabelKey is the label cm-beetle sets on every NodeGroup it
// provisions, holding the comma-separated source machine ids the NodeGroup was
// recommended from (a single id for a 1:1 NodeGroup).
const sourceMachineIdsLabelKey = "cm-source-machine-ids"

// resolveNodeSourceMachineID returns the source machine id a tumblebug node was
// provisioned for, or "" if it can't be determined.
//
// cb-tumblebug copies the NodeGroup label verbatim onto every node in the group,
// so for a NodeGroup of N nodes each node carries the full list of N ids. The
// node's own entry is picked by its 1-based index within the group: cb-tumblebug
// names NodeGroup members "<nodeGroup>-1", "-2", ... in creation order, which is
// the same order cm-beetle used to build the list.
func resolveNodeSourceMachineID(node model.TBNodeInfo) string {
	ids := node.Label[sourceMachineIdsLabelKey]
	if ids == "" {
		return ""
	}

	idList := strings.Split(ids, ",")
	if len(idList) == 1 {
		return strings.TrimSpace(idList[0])
	}

	idx := nodeGroupIndex(node.Name)
	if idx < 1 || idx > len(idList) {
		return ""
	}

	return strings.TrimSpace(idList[idx-1])
}

// nodeGroupIndex extracts the 1-based NodeGroup member index from a node name's
// trailing "-N" suffix. Returns 0 if the name has no such numeric suffix.
func nodeGroupIndex(nodeName string) int {
	i := strings.LastIndex(nodeName, "-")
	if i < 0 || i == len(nodeName)-1 {
		return 0
	}

	n, err := strconv.Atoi(nodeName[i+1:])
	if err != nil || n < 1 {
		return 0
	}

	return n
}

func PrepareSoftwareMigration(executionID string, targetServers []softwaremodel.MigrationServer, nsId string, infraId string) ([]Execution, []model.TargetMapping, error) {
	var sourceClient *ssh.Client
	var targetClient *ssh.Client
	var target *model.Target
	var err error

	var exList = make([]Execution, 0)
	var targetMappings []model.TargetMapping

	// The target infra is identical for every source server, and cb-tumblebug
	// rate-limits its /infra/:infraId route (2 req/s). Fetch it once up front and
	// reuse it for all node matching instead of re-fetching per server (which tripped
	// the limiter and surfaced as "can't find matched target node").
	tbInfraInfo, err := getTumblebugInfra(nsId, infraId)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get target infra: %v", err)
	}

	for _, server := range targetServers {
		var softwareMigrationStatusList []model.SoftwareMigrationStatus

		sourceClient, err = ssh.NewSSHClient(ssh.ConnectionTypeSource, server.SourceConnectionInfoID, "", "")
		if err != nil {
			return nil, nil, fmt.Errorf("failed to connect to source host: %v", err)
		}

		nodeId, err := getNodeId(tbInfraInfo, server.SourceConnectionInfoID)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get node ID: %v", err)
		}

		target = &model.Target{
			NamespaceID: nsId,
			InfraID:     infraId,
			NodeID:      nodeId,
		}

		targetClient, err = ssh.NewSSHClient(ssh.ConnectionTypeTarget, target.NodeID, target.NamespaceID, target.InfraID)
		if err != nil {
			_ = sourceClient.Close()

			return nil, nil, fmt.Errorf("failed to connect to target host: %v", err)
		}

		filteredBinaries := make([]softwaremodel.BinaryMigrationInfo, 0, len(server.MigrationList.Binaries))
		for _, execution := range server.MigrationList.Binaries {
			softwareMigrationStatus := model.SoftwareMigrationStatus{
				ExecutionID:            executionID,
				SourceConnectionInfoID: server.SourceConnectionInfoID,
				NamespaceID:            nsId,
				InfraID:                infraId,
				NodeID:                 nodeId,
				Order:                  execution.Order,
				SoftwareName:           execution.Name,
				SoftwareVersion:        execution.Version,
				SoftwareInstallType:    softwaremodel.SoftwareTypeBinary,
				Status:                 "ready",
				StartedAt:              time.Time{},
				UpdatedAt:              time.Time{},
				ErrorMessage:           "",
			}

			// Base/init daemons (systemd, rpcbind, ...) are recorded as "skipped"
			// with a reason rather than dropped, so the operator can see what was not
			// migrated and why instead of the item silently disappearing.
			if reason := baseBinarySkipReason(execution.Name); reason != "" {
				softwareMigrationStatus.Status = "skipped"
				softwareMigrationStatus.ErrorMessage = reason
			} else {
				filteredBinaries = append(filteredBinaries, execution)
			}

			softwareMigrationStatusList = append(softwareMigrationStatusList, softwareMigrationStatus)
			_, err = dao.SoftwareMigrationStatusCreate(&softwareMigrationStatus)
			if err != nil {
				logger.Println(logger.ERROR, true, "Failed to create software migration status ("+
					"SoftwareName: "+softwareMigrationStatus.SoftwareName+", "+
					"SoftwareVersion: "+softwareMigrationStatus.SoftwareVersion+", "+
					"SoftwareInstallType: "+string(softwareMigrationStatus.SoftwareInstallType)+")")
			}
		}

		// Keep the migration list in sync with the filtered binary status list.
		server.MigrationList.Binaries = filteredBinaries

		filteredPackages := make([]softwaremodel.PackageMigrationInfo, 0, len(server.MigrationList.Packages))
		for _, execution := range server.MigrationList.Packages {
			softwareMigrationStatus := model.SoftwareMigrationStatus{
				ExecutionID:            executionID,
				SourceConnectionInfoID: server.SourceConnectionInfoID,
				NamespaceID:            nsId,
				InfraID:                infraId,
				NodeID:                 nodeId,
				Order:                  execution.Order,
				SoftwareName:           execution.Name,
				SoftwareVersion:        execution.Version,
				SoftwareInstallType:    softwaremodel.SoftwareTypePackage,
				Status:                 "ready",
				StartedAt:              time.Time{},
				UpdatedAt:              time.Time{},
				ErrorMessage:           "",
			}

			// Base OS / cloud-agent / host-daemon packages are recorded as "skipped"
			// with a reason (target already ships them) instead of being dropped, so
			// the status list stays complete and auditable.
			if reason := basePackageSkipReason(execution.Name, execution.Type, execution.Channel); reason != "" {
				softwareMigrationStatus.Status = "skipped"
				softwareMigrationStatus.ErrorMessage = reason
			} else {
				filteredPackages = append(filteredPackages, execution)
			}

			softwareMigrationStatusList = append(softwareMigrationStatusList, softwareMigrationStatus)
			_, err = dao.SoftwareMigrationStatusCreate(&softwareMigrationStatus)
			if err != nil {
				logger.Println(logger.ERROR, true, "Failed to create software migration status ("+
					"SoftwareName: "+softwareMigrationStatus.SoftwareName+", "+
					"SoftwareVersion: "+softwareMigrationStatus.SoftwareVersion+", "+
					"SoftwareInstallType: "+string(softwareMigrationStatus.SoftwareInstallType)+")")
			}
		}

		// Keep the migration list in sync with the filtered status list.
		server.MigrationList.Packages = filteredPackages

		for _, execution := range server.MigrationList.Containers {
			softwareMigrationStatus := model.SoftwareMigrationStatus{
				ExecutionID:            executionID,
				SourceConnectionInfoID: server.SourceConnectionInfoID,
				NamespaceID:            nsId,
				InfraID:                infraId,
				NodeID:                 nodeId,
				Order:                  execution.Order,
				SoftwareName:           execution.Name,
				SoftwareVersion:        execution.ContainerImage.ImageVersion,
				SoftwareInstallType:    softwaremodel.SoftwareTypeContainer,
				Status:                 "ready",
				StartedAt:              time.Time{},
				UpdatedAt:              time.Time{},
				ErrorMessage:           "",
			}
			softwareMigrationStatusList = append(softwareMigrationStatusList, softwareMigrationStatus)
			_, err = dao.SoftwareMigrationStatusCreate(&softwareMigrationStatus)
			if err != nil {
				logger.Println(logger.ERROR, true, "Failed to create software migration status ("+
					"SoftwareName: "+softwareMigrationStatus.SoftwareName+", "+
					"SoftwareVersion: "+softwareMigrationStatus.SoftwareVersion+", "+
					"SoftwareInstallType: "+string(softwareMigrationStatus.SoftwareInstallType)+")")
			}
		}

		// Kubernetes items are recorded as "skipped" with a pointer to the k8s
		// migration API instead of being dropped, so the status list shows them.
		for _, execution := range server.MigrationList.Kubernetes {
			softwareMigrationStatus := kubernetesSkippedStatus(executionID, server.SourceConnectionInfoID, nsId, infraId, nodeId, execution)
			softwareMigrationStatusList = append(softwareMigrationStatusList, softwareMigrationStatus)
			_, err = dao.SoftwareMigrationStatusCreate(&softwareMigrationStatus)
			if err != nil {
				logger.Println(logger.ERROR, true, "Failed to create software migration status ("+
					"SoftwareName: "+softwareMigrationStatus.SoftwareName+", "+
					"SoftwareVersion: "+softwareMigrationStatus.SoftwareVersion+", "+
					"SoftwareInstallType: "+string(softwareMigrationStatus.SoftwareInstallType)+")")
			}
		}

		exList = append(exList, Execution{
			ExecutionID:            executionID,
			MigrationList:          &server.MigrationList,
			MigrationStatusList:    softwareMigrationStatusList,
			SourceConnectionInfoID: server.SourceConnectionInfoID,
			Target:                 *target,
			SourceClient:           sourceClient,
			TargetClient:           targetClient,
		})

		targetMappings = append(targetMappings, model.TargetMapping{
			SourceConnectionInfoID: server.SourceConnectionInfoID,
			Target:                 *target,
			Status:                 "ready",
		})
	}

	_, err = dao.ExecutionStatusCreate(&model.ExecutionStatus{
		ExecutionID:    executionID,
		TargetMappings: targetMappings,
		StartedAt:      time.Now(),
		FinishedAt:     time.Time{},
	})
	if err != nil {
		logger.Println(logger.ERROR, true, "Failed to create execution status ("+
			"ExecutionID: "+executionID+")")
		return nil, nil, err
	}

	return exList, targetMappings, nil
}

// migrationRetryCount is how many times each software's migration is attempted
// before it is marked failed.
const migrationRetryCount = 3

// executionStatusMu serializes read-modify-write updates to the shared
// ExecutionStatus row. Each target runs MigrateSoftware in its own goroutine, so
// without this a goroutine that loaded the row early would overwrite sibling
// targets' statuses with stale values on write-back (a lost update that left
// finished targets stuck at "ready").
var executionStatusMu sync.Mutex

// setTargetMappingStatus re-reads the current ExecutionStatus, updates only this
// execution's own target mapping, then writes it back under a lock so concurrent
// target goroutines don't clobber each other's status.
func setTargetMappingStatus(execution *Execution, status string, setFinishedAt bool) {
	executionStatusMu.Lock()
	defer executionStatusMu.Unlock()

	executionStatus, err := dao.ExecutionStatusGet(execution.ExecutionID)
	if err != nil {
		logger.Println(logger.ERROR, true, "setTargetMappingStatus: ExecutionID="+execution.ExecutionID+
			", NODE_ID="+execution.Target.NodeID+", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			", Error=failed to get execution status: "+err.Error())
		return
	}

	for i := range executionStatus.TargetMappings {
		tm := &executionStatus.TargetMappings[i]
		if tm.Target.NamespaceID == execution.Target.NamespaceID &&
			tm.Target.InfraID == execution.Target.InfraID &&
			tm.Target.NodeID == execution.Target.NodeID &&
			tm.SourceConnectionInfoID == execution.SourceConnectionInfoID {
			tm.Status = status
			break
		}
	}

	if setFinishedAt {
		executionStatus.FinishedAt = time.Now()
	}

	if err := dao.ExecutionStatusUpdate(executionStatus); err != nil {
		logger.Println(logger.ERROR, true, "setTargetMappingStatus: ExecutionID="+execution.ExecutionID+
			", NODE_ID="+execution.Target.NodeID+", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			", Error=failed to update execution status: "+err.Error())
	}
}

// skipItemError signals that an item should be recorded as "skipped" rather than
// "failed" — it is not a real migratable item on this host (e.g. a process that
// runs inside a container and was collected as a host binary in error). It is not
// retried and does not turn the overall execution into "finished with error".
type skipItemError struct{ reason string }

func (e *skipItemError) Error() string { return e.reason }

// runItemWithRetry marks the item "installing", runs fn up to migrationRetryCount
// times, and records the terminal status ("finished", "failed" or "skipped") once.
// Retrying the whole item — rather than flipping the per-target status on the first
// failed attempt — keeps a later success from being reported as an error. Returns
// the final error (nil on success or skip).
func runItemWithRetry(execution *Execution, ms *model.SoftwareMigrationStatus, exStatus *string,
	migrationLogger *Logger, label string, fn func() error) error {
	updateSoftwareInstallStatus(execution, exStatus, ms, "installing", "", true)

	var err error
	for attempt := 1; attempt <= migrationRetryCount; attempt++ {
		if err = fn(); err == nil {
			if attempt > 1 {
				migrationLogger.Printf(INFO, "%s migration succeeded on attempt %d/%d\n", label, attempt, migrationRetryCount)
			}
			break
		}
		// A skip is a deliberate, non-retryable no-op; record it and stop.
		var skip *skipItemError
		if errors.As(err, &skip) {
			migrationLogger.Printf(INFO, "%s skipped: %s\n", label, skip.reason)
			updateSoftwareInstallStatus(execution, exStatus, ms, "skipped", skip.reason, false)
			return nil
		}
		migrationLogger.Printf(WARN, "%s migration attempt %d/%d failed: %v\n", label, attempt, migrationRetryCount, err)
	}

	if err != nil {
		logger.Println(logger.ERROR, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
			", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
			", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			", Software="+ms.SoftwareName+", Error="+err.Error())
		updateSoftwareInstallStatus(execution, exStatus, ms, "failed", err.Error(), false)
		return err
	}

	updateSoftwareInstallStatus(execution, exStatus, ms, "finished", "", false)
	return nil
}

func updateSoftwareInstallStatus(execution *Execution, exStatus *string,
	softwareMigrationStatus *model.SoftwareMigrationStatus, status string, errMsg string, updateStartedTime bool) {
	if status == "failed" {
		*exStatus = "finished with error"
	}

	softwareMigrationStatus.Status = status
	softwareMigrationStatus.ErrorMessage = errMsg
	now := time.Now()
	if updateStartedTime {
		softwareMigrationStatus.StartedAt = now
	}
	softwareMigrationStatus.UpdatedAt = now

	err := dao.SoftwareMigrationStatusUpdate(softwareMigrationStatus)
	if err != nil {
		logger.Println(logger.ERROR, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
			", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
			", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			", Error="+err.Error())
	}
}

func getBinary(execution *Execution, packageMigrationStatus *model.SoftwareMigrationStatus) *softwaremodel.BinaryMigrationInfo {
	for _, b := range execution.MigrationList.Binaries {
		if b.Order == packageMigrationStatus.Order {
			return &b
		}
	}

	return nil
}

func getPackage(execution *Execution, packageMigrationStatus *model.SoftwareMigrationStatus) *softwaremodel.PackageMigrationInfo {
	for _, p := range execution.MigrationList.Packages {
		if p.Order == packageMigrationStatus.Order {
			return &p
		}
	}

	return nil
}

func getContainer(execution *Execution, packageMigrationStatus *model.SoftwareMigrationStatus) *softwaremodel.ContainerMigrationInfo {
	for _, c := range execution.MigrationList.Containers {
		if c.Order == packageMigrationStatus.Order {
			return &c
		}
	}

	return nil
}

const kubernetesSkipReason = "Kubernetes migration is served by POST /grasshopper/k8s/migrate"

// kubernetesSkippedStatus builds the "skipped" status row for a Kubernetes item
// of the software migration list.
func kubernetesSkippedStatus(executionID string, sourceConnectionInfoID string, nsId string, infraId string, nodeId string,
	k softwaremodel.KubernetesMigrationInfo) model.SoftwareMigrationStatus {
	return model.SoftwareMigrationStatus{
		ExecutionID:            executionID,
		SourceConnectionInfoID: sourceConnectionInfoID,
		NamespaceID:            nsId,
		InfraID:                infraId,
		NodeID:                 nodeId,
		Order:                  k.Order,
		SoftwareName:           "kubernetes",
		SoftwareVersion:        k.Version,
		SoftwareInstallType:    softwaremodel.SoftwareTypeKubernetes,
		Status:                 "skipped",
		StartedAt:              time.Time{},
		UpdatedAt:              time.Time{},
		ErrorMessage:           kubernetesSkipReason,
	}
}

func MigrateSoftware(execution *Execution) {
	exStatus := "finished"
	var err error

	// Mark this target running. setTargetMappingStatus re-reads and writes back
	// under a lock so concurrent target goroutines don't clobber each other.
	setTargetMappingStatus(execution, "running", false)

	defer func() {
		_ = execution.SourceClient.Close()
		_ = execution.TargetClient.Close()
		setTargetMappingStatus(execution, exStatus, true)
	}()

	// Cache system types once at the beginning
	var sourceSystemType, targetSystemType SystemType
	migrationLogger, loggerErr := initLoggerWithUUID(execution.ExecutionID)
	if loggerErr != nil {
		logger.Println(logger.ERROR, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
			", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
			", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
			", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			", Error=failed to initialize logger: "+loggerErr.Error())
		exStatus = "failed"
		return
	}
	defer migrationLogger.Close()

	sourceSystemType, err = getSystemType(execution.SourceClient, migrationLogger)
	if err != nil {
		logger.Println(logger.ERROR, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
			", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
			", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			", Error=failed to detect source system type: "+err.Error())
		exStatus = "failed"
		return
	}

	targetSystemType, err = getSystemType(execution.TargetClient, migrationLogger)
	if err != nil {
		logger.Println(logger.ERROR, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
			", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
			", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			", Error=failed to detect target system type: "+err.Error())
		exStatus = "failed"
		return
	}

	if sourceSystemType != targetSystemType {
		logger.Println(logger.ERROR, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
			", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
			", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			", Error=system type mismatch")
		exStatus = "failed"
		return
	}

	// Install container runtime
	var dockerRuntimeChecked bool
	var podmanRuntimeChecked bool
	for _, ex := range execution.MigrationList.Containers {
		if ex.Runtime == string(softwaremodel.SoftwareContainerRuntimeTypeDocker) && !dockerRuntimeChecked {
			err = runtimeInstaller(execution.TargetClient, softwaremodel.SoftwareContainerRuntimeTypeDocker, migrationLogger)
			if err != nil {
				logger.Println(logger.ERROR, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
					", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
					", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
					", InstallType=container, Error="+err.Error())
			}
			dockerRuntimeChecked = true
		} else if ex.Runtime == string(softwaremodel.SoftwareContainerRuntimeTypePodman) && !podmanRuntimeChecked {
			err = runtimeInstaller(execution.TargetClient, softwaremodel.SoftwareContainerRuntimeTypePodman, migrationLogger)
			if err != nil {
				logger.Println(logger.ERROR, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
					", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
					", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
					", InstallType=container, Error="+err.Error())
			}
			podmanRuntimeChecked = true
		}
	}

	if len(execution.MigrationList.Packages) > 0 {
		logger.Println(logger.INFO, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
			", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
			", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			"migrateSoftware: Starting repository and GPG keys migration")

		// Migrate repository configuration
		if err := MigrateRepositoryConfiguration(execution.SourceClient, execution.TargetClient, execution.ExecutionID, migrationLogger); err != nil {
			logger.Println(logger.ERROR, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
				", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
				", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
				"migrateSoftware: Repository migration failed: "+err.Error())
			// Continue with package migration even if repo migration fails
		} else {
			logger.Println(logger.INFO, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
				", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
				", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
				"migrateSoftware: Repository migration completed successfully")
		}

		// Update the package index once before any package is installed, whether
		// or not the repository migration succeeded.
		skipped, err := updatePackageRepositories(execution.TargetClient, migrationLogger)
		if len(skipped) > 0 {
			migrationLogger.Printf(WARN, "Repository update completed with warnings: %d repositories skipped\n", len(skipped))
		}
		if err != nil {
			migrationLogger.Printf(WARN, "Repository update failed: %v\n", err)
		} else if len(skipped) == 0 {
			migrationLogger.Printf(INFO, "Repository update completed\n")
		}
	}

	// Start software migration in order. Each software is attempted up to
	// migrationRetryCount times before it is recorded as failed.
	for i := range execution.MigrationStatusList {
		ms := &execution.MigrationStatusList[i]

		// Items filtered out at preparation time carry a terminal "skipped" status
		// and a reason; leave them as-is.
		if ms.Status == "skipped" {
			continue
		}

		switch ms.SoftwareInstallType {
		case softwaremodel.SoftwareTypeBinary:
			binary := getBinary(execution, ms)
			if binary == nil {
				continue
			}

			_ = runItemWithRetry(execution, ms, &exStatus, migrationLogger, "binary "+binary.Name, func() error {
				return binaryMigrator(execution.SourceClient, execution.TargetClient, binary, execution.ExecutionID, migrationLogger)
			})
		case softwaremodel.SoftwareTypePackage:
			pkg := getPackage(execution, ms)
			if pkg == nil {
				continue
			}

			// Recover the package kind when it was not set upstream (e.g. a snap in a
			// migration list frozen into the workflow before snap support existed), so
			// it is not misrouted to the OS package manager and failed.
			resolvePackageType(execution.SourceClient, pkg, migrationLogger)

			// snap/flatpak are installed by their own package managers, not the
			// target OS package manager / Ansible playbook flow below.
			if pkg.Type == softwaremodel.SoftwarePackageTypeSnap {
				_ = runItemWithRetry(execution, ms, &exStatus, migrationLogger, "snap "+pkg.Name, func() error {
					return snapMigrator(execution.SourceClient, execution.TargetClient, pkg, execution.ExecutionID, migrationLogger)
				})
				continue
			}
			if pkg.Type == softwaremodel.SoftwarePackageTypeFlatpak {
				_ = runItemWithRetry(execution, ms, &exStatus, migrationLogger, "flatpak "+pkg.Name, func() error {
					return flatpakMigrator(execution.SourceClient, execution.TargetClient, pkg, execution.ExecutionID, migrationLogger)
				})
				continue
			}

			installErr := runItemWithRetry(execution, ms, &exStatus, migrationLogger, "package "+pkg.Name, func() error {
				if err := runPlaybook(execution.ExecutionID, "package", pkg.Name, execution.TargetClient.SSHTarget); err != nil {
					// A package whose default config binds an IPv6 socket (e.g. nginx
					// "listen [::]:80") fails its post-install service start on a target
					// with IPv6 disabled. Neutralize the IPv6 binds and finish
					// configuring; if the package ends up installed, treat it as
					// recovered instead of failing the whole item.
					if !neutralizeIPv6ListenDirectives(execution.TargetClient, migrationLogger) ||
						!packageIsInstalled(execution.TargetClient, pkg.Name) {
						return err
					}
					migrationLogger.Printf(INFO, "Package %s recovered after neutralizing IPv6 listen directives on the IPv6-disabled target\n", pkg.Name)
				}
				if err := configCopier(execution.SourceClient, execution.TargetClient, pkg.Name, execution.ExecutionID, migrationLogger); err != nil {
					return err
				}
				// The migrated source config may itself bind IPv6 (the source had IPv6);
				// neutralize again so the service restart below succeeds on IPv4.
				neutralizeIPv6ListenDirectives(execution.TargetClient, migrationLogger)
				if err := serviceMigrator(execution.SourceClient, execution.TargetClient, pkg.Name, execution.ExecutionID, migrationLogger); err != nil {
					return err
				}
				return nil
			})

			// A database server package installs empty; migrate its databases and
			// users so dependent apps (e.g. WordPress) work. Non-fatal on error: the
			// package itself installed successfully. Only attempt it once the package
			// migration itself succeeded.
			if installErr == nil && isDatabaseServerPackage(pkg.Name) {
				if err := migrateSQLDatabase(execution.SourceClient, execution.TargetClient, execution.ExecutionID, migrationLogger); err != nil {
					logger.Println(logger.ERROR, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
						", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
						", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
						", InstallType=package, DatabaseMigration, Error="+err.Error())
					migrationLogger.Printf(WARN, "Database migration for %s did not complete: %v\n", pkg.Name, err)
				}
			}
		case softwaremodel.SoftwareTypeContainer:
			container := getContainer(execution, ms)
			if container == nil {
				continue
			}

			_ = runItemWithRetry(execution, ms, &exStatus, migrationLogger, "container "+container.Name, func() error {
				return migrateContainerItem(execution, container, migrationLogger)
			})
		}
	}
}

// migrateContainerItem migrates a single container to the target: pull the image
// (falling back to save / commit+save then load when pull fails), verify it,
// validate ports, then recreate the workload via docker/podman compose or a
// direct run. It returns an error on any fatal step so the caller can retry and
// record the terminal status.
func migrateContainerItem(execution *Execution, container *softwaremodel.ContainerMigrationInfo, migrationLogger *Logger) error {
	logger.Println(logger.DEBUG, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
		", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
		", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
		", InstallType=container, ContainerName="+container.Name)

	sourceRuntime := container.Runtime // sourceRuntime
	runtime := container.Runtime       // targetRuntime

	imageRef := fmt.Sprintf("%s:%s", container.ContainerImage.ImageName, container.ContainerImage.ImageVersion)

	// 1. image pull
	pullCmd := sudoWrapper(fmt.Sprintf("%s pull %s", runtime, imageRef), execution.TargetClient.SSHTarget.Password)
	if _, err := execution.TargetClient.RunWithRetry(pullCmd); err != nil {
		migrationLogger.Printf(INFO, "pull failed, trying save/load fallback: %s\n", imageRef)

		saveTempDir := fmt.Sprintf("/tmp/grasshopper_save_%s", execution.ExecutionID)
		tarPath := fmt.Sprintf("%s/image.tar", saveTempDir)

		cleanup := func() {
			_, _ = execution.SourceClient.RunWithRetry(sudoWrapper(fmt.Sprintf("rm -rf %s", saveTempDir), execution.SourceClient.SSHTarget.Password))
			_, _ = execution.TargetClient.RunWithRetry(sudoWrapper(fmt.Sprintf("rm -rf %s", saveTempDir), execution.TargetClient.SSHTarget.Password))
		}

		mkdirCmd := sudoWrapper(fmt.Sprintf("mkdir -p %s", saveTempDir), execution.SourceClient.SSHTarget.Password)
		if _, serr := execution.SourceClient.RunWithRetry(mkdirCmd); serr != nil {
			return fmt.Errorf("mkdir failed: %v", serr)
		}

		var saveCmdStr string
		if sourceRuntime == string(softwaremodel.SoftwareContainerRuntimeTypePodman) {
			saveCmdStr = fmt.Sprintf("%s save --format oci-archive -o %s %s", sourceRuntime, tarPath, imageRef)
		} else {
			saveCmdStr = fmt.Sprintf("%s save -o %s %s", sourceRuntime, tarPath, imageRef)
		}
		saveCmd := sudoWrapper(saveCmdStr, execution.SourceClient.SSHTarget.Password)

		if _, serr := execution.SourceClient.RunWithRetry(saveCmd); serr != nil {
			// save 실패 시 commit으로 스냅샷 후 재시도
			migrationLogger.Printf(INFO, "save failed, trying commit fallback: %s\n", container.Name)

			commitTag := fmt.Sprintf("grasshopper-snapshot-%s", container.Name)
			commitCmd := sudoWrapper(fmt.Sprintf("%s commit %s %s", sourceRuntime, container.ContainerId, commitTag), execution.SourceClient.SSHTarget.Password)
			if _, cerr := execution.SourceClient.RunWithRetry(commitCmd); cerr != nil {
				cleanup()
				return fmt.Errorf("commit failed: %v", cerr)
			}

			saveCmd2 := sudoWrapper(fmt.Sprintf("%s save -o %s %s", sourceRuntime, tarPath, commitTag), execution.SourceClient.SSHTarget.Password)
			if _, serr2 := execution.SourceClient.RunWithRetry(saveCmd2); serr2 != nil {
				cleanup()
				return fmt.Errorf("save after commit failed: %v", serr2)
			}

			_, _ = execution.SourceClient.RunWithRetry(sudoWrapper(fmt.Sprintf("%s rmi %s", sourceRuntime, commitTag), execution.SourceClient.SSHTarget.Password))
		}

		if terr := copyDirectoryWithChunks(execution.SourceClient, execution.TargetClient, saveTempDir, execution.ExecutionID, migrationLogger); terr != nil {
			cleanup()
			return fmt.Errorf("transfer failed: %v", terr)
		}

		loadCmd := sudoWrapper(fmt.Sprintf("%s load -i %s", runtime, tarPath), execution.TargetClient.SSHTarget.Password)
		out, lerr := execution.TargetClient.RunWithRetry(loadCmd)
		if lerr != nil {
			migrationLogger.Printf(INFO, "load failed: %s\n", lerr.Error())
			cleanup()
			return fmt.Errorf("load failed: %v", lerr)
		}

		migrationLogger.Printf(INFO, "load success: %s\n", out)
		outStr := string(out)
		var loadedImage string
		for _, line := range strings.Split(outStr, "\n") {
			if strings.Contains(line, "Loaded image:") || strings.Contains(line, "Loaded image(s):") {
				loadedImage = strings.TrimSpace(line)
				loadedImage = strings.TrimPrefix(loadedImage, "Loaded image(s):")
				loadedImage = strings.TrimPrefix(loadedImage, "Loaded image:")
				loadedImage = strings.TrimSpace(loadedImage)
				break
			}
		}
		if loadedImage != "" {
			tagCmd := sudoWrapper(fmt.Sprintf("%s tag %s %s", runtime, loadedImage, imageRef), execution.TargetClient.SSHTarget.Password)
			if _, terr := execution.TargetClient.RunWithRetry(tagCmd); terr != nil {
				migrationLogger.Printf(INFO, "tag failed (non-fatal): %s\n", terr.Error())
			} else {
				migrationLogger.Printf(INFO, "tag success: %s -> %s\n", loadedImage, imageRef)
			}
		} else {
			migrationLogger.Printf(INFO, "could not parse loaded image name\n")
		}

		// SHA-256 image ID verification
		sourceImageID := ""
		sourceInspectCmd := sudoWrapper(fmt.Sprintf("%s inspect --format='{{.Id}}' %s", sourceRuntime, imageRef), execution.SourceClient.SSHTarget.Password)
		if srcOut, serr := execution.SourceClient.RunWithRetry(sourceInspectCmd); serr != nil {
			// commit fallback 케이스 - 소스 이미지 없을 수 있음
			migrationLogger.Printf(INFO, "source inspect failed (commit fallback case), skipping sha256 compare: %s\n", serr.Error())
		} else {
			sourceImageID = strings.TrimSpace(string(srcOut))
		}

		targetInspectCmd := sudoWrapper(fmt.Sprintf("%s inspect --format='{{.Id}}' %s", runtime, imageRef), execution.TargetClient.SSHTarget.Password)
		tgtOut, terr := execution.TargetClient.RunWithRetry(targetInspectCmd)
		if terr != nil {
			migrationLogger.Printf(INFO, "target inspect failed, image may not exist: %s\n", terr.Error())
			cleanup()
			return fmt.Errorf("image not found on target after load: %v", terr)
		}
		targetImageID := strings.TrimSpace(string(tgtOut))
		if sourceImageID != "" {
			if sourceImageID != targetImageID {
				migrationLogger.Printf(INFO, "sha256 mismatch: source=%s, target=%s\n", sourceImageID, targetImageID)
				cleanup()
				return fmt.Errorf("image sha256 mismatch: source=%s, target=%s", sourceImageID, targetImageID)
			}
			migrationLogger.Printf(INFO, "sha256 verified: %s\n", targetImageID)
		} else {
			migrationLogger.Printf(INFO, "target image exists (sha256 skipped, commit fallback): %s\n", targetImageID)
		}

		cleanup()
	}

	// 2. port validation
	if err := listenPortsValidator(execution.SourceClient, execution.TargetClient, container.Name, migrationLogger); err != nil {
		return err
	}

	// 3. copy docker compose
	if container.DockerComposePath != "" {
		baseDir := filepath.Dir(container.DockerComposePath) // => /home/ubuntu
		dockerComposeFile := filepath.Base(container.DockerComposePath)

		logger.Println(logger.INFO, true, "migrateSoftware: ExecutionID="+execution.ExecutionID+
			", NS_ID="+execution.Target.NamespaceID+", INFRA_ID="+execution.Target.InfraID+", NODE_ID="+execution.Target.NodeID+
			", SourceConnectionInfoID="+execution.SourceConnectionInfoID+
			"ExecutionID="+execution.ExecutionID+", Info=Copying full directory: "+baseDir)

		if err := copyDirectoryWithChunks(execution.SourceClient, execution.TargetClient, baseDir, execution.ExecutionID, migrationLogger); err != nil {
			return err
		}

		// 3-1 volume
		for _, mount := range container.MountPaths {
			hostPath := strings.Split(mount, ":")[0]
			if err := copyDirectoryWithChunks(execution.SourceClient, execution.TargetClient, hostPath, execution.ExecutionID, migrationLogger); err != nil {
				return fmt.Errorf("failed to copy volume %s: %v", hostPath, err)
			}
		}

		// 3-2 create compose network
		if container.NetworkMode != "" && container.NetworkMode != "bridge" {
			rmCmd := fmt.Sprintf("%s network rm %s || true", runtime, container.NetworkMode)
			rmNetCmd := sudoWrapper(rmCmd, execution.TargetClient.SSHTarget.Password)
			_, _ = execution.TargetClient.RunWithRetry(rmNetCmd)
		}

		var composeUpCmd string
		if runtime == string(softwaremodel.SoftwareContainerRuntimeTypePodman) {
			composeUpCmd = fmt.Sprintf("cd %s && podman-compose -f %s up -d", baseDir, dockerComposeFile)
		} else {
			composeUpCmd = fmt.Sprintf("cd %s && docker compose -f %s up -d", baseDir, dockerComposeFile)
		}
		composeCmd := sudoWrapper(composeUpCmd, execution.TargetClient.SSHTarget.Password)

		if _, err := execution.TargetClient.RunWithRetry(composeCmd); err != nil {
			migrationLogger.Printf(INFO, "compose up failed: %s\n", err.Error())
			return err
		}
		migrationLogger.Printf(INFO, "compose up success: %s\n", container.Name)
		return nil
	}

	// 4. generate network
	if container.NetworkMode != "" && container.NetworkMode != "bridge" {
		checkCmd := fmt.Sprintf("%s network ls --format '{{.Name}}' | grep -w %s", runtime, container.NetworkMode)
		checkNetCmd := sudoWrapper(checkCmd, execution.TargetClient.SSHTarget.Password)

		if _, err := execution.TargetClient.RunWithRetry(checkNetCmd); err != nil {
			createCmd := fmt.Sprintf("%s network create %s", runtime, container.NetworkMode)
			createNetCmd := sudoWrapper(createCmd, execution.TargetClient.SSHTarget.Password)

			if _, cerr := execution.TargetClient.RunWithRetry(createNetCmd); cerr != nil {
				return cerr
			}
		}
	}

	// 5. docker run
	baseCmd := fmt.Sprintf("%s run -d --name %s", runtime, container.Name)

	validatedPorts := make(map[int]bool)
	for _, port := range container.ContainerPorts {
		if port.HostPort > 0 && !validatedPorts[port.HostPort] {
			baseCmd += fmt.Sprintf(" -p %d:%d/%s", port.HostPort, port.ContainerPort, port.Protocol)
			validatedPorts[port.HostPort] = true
		}
	}

	for _, mount := range container.MountPaths {
		hostPath := strings.Split(mount, ":")[0]
		if err := copyDirectoryWithChunks(execution.SourceClient, execution.TargetClient, hostPath, execution.ExecutionID, migrationLogger); err != nil {
			return fmt.Errorf("failed to copy mount path %s: %v", hostPath, err)
		}
		baseCmd += fmt.Sprintf(" -v %s", mount)
	}

	for _, env := range container.Envs {
		baseCmd += fmt.Sprintf(" -e %s=%s", env.Name, env.Value)
	}
	if container.NetworkMode != "" {
		baseCmd += fmt.Sprintf(" --network %s", container.NetworkMode)
	}
	if container.RestartPolicy != "" {
		baseCmd += fmt.Sprintf(" --restart %s", container.RestartPolicy)
	}
	baseCmd += " " + imageRef

	runCmd := sudoWrapper(baseCmd, execution.TargetClient.SSHTarget.Password)
	migrationLogger.Printf(INFO, "running container cmd: %s\n", runCmd)

	if _, err := execution.TargetClient.RunWithRetry(runCmd); err != nil {
		migrationLogger.Printf(INFO, "container run failed: %s\n", err.Error())
		return err
	}
	migrationLogger.Printf(INFO, "container run success: %s\n", container.Name)
	return nil
}
