package target

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	incus "github.com/lxc/incus/v7/client"
	incusAPI "github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/osarch"
	"github.com/lxc/incus/v7/shared/osinfo"
	"github.com/lxc/incus/v7/shared/revert"
	incusTLS "github.com/lxc/incus/v7/shared/tls"
	"gopkg.in/yaml.v3"

	"github.com/FuturFusion/migration-manager/internal/migration"
	"github.com/FuturFusion/migration-manager/internal/properties"
	"github.com/FuturFusion/migration-manager/internal/server/sys"
	"github.com/FuturFusion/migration-manager/internal/util"
	"github.com/FuturFusion/migration-manager/internal/version"
	"github.com/FuturFusion/migration-manager/shared/api"
)

// DefaultConnectionTimeout is the default timeout for connecting to an Incus target.
const DefaultConnectionTimeout = 5 * time.Minute

type InternalIncusTarget struct {
	InternalTarget      `yaml:",inline"`
	api.IncusProperties `yaml:",inline"`

	incusConnectionArgs *incus.ConnectionArgs
	incusClient         incus.InstanceServer
}

var _ Target = &InternalIncusTarget{}

var NewTarget = func(t api.Target) (Target, error) {
	switch t.TargetType {
	case api.TARGETTYPE_INCUS:
		return newInternalIncusTargetFrom(t)
	default:
		return nil, fmt.Errorf("Unknown target type %q", t.TargetType)
	}
}

func newInternalIncusTargetFrom(apiTarget api.Target) (*InternalIncusTarget, error) {
	if apiTarget.TargetType != api.TARGETTYPE_INCUS {
		return nil, errors.New("Target is not of type Incus")
	}

	var connProperties api.IncusProperties

	err := json.Unmarshal(apiTarget.Properties, &connProperties)
	if err != nil {
		return nil, err
	}

	connTimeout := DefaultConnectionTimeout
	if connProperties.ConnectionTimeout != (api.Duration{}) {
		connTimeout = connProperties.ConnectionTimeout.Duration
	}

	return &InternalIncusTarget{
		InternalTarget: InternalTarget{
			Target:            apiTarget,
			connectionTimeout: connTimeout,
		},
		IncusProperties: connProperties,
	}, nil
}

func (t *InternalIncusTarget) Connect(ctx context.Context) error {
	if t.isConnected {
		return fmt.Errorf("Already connected to endpoint %q", t.Endpoint)
	}

	authType := incusAPI.AuthenticationMethodTLS
	if t.TLSClientKey == "" {
		authType = incusAPI.AuthenticationMethodOIDC
	}

	var err error
	t.incusConnectionArgs, t.incusClient, err = t.client(ctx)
	if err != nil {
		return err
	}

	// Do a quick check to see if our authentication was accepted by the server.
	srv, _, err := t.incusClient.GetServer()
	if err != nil {
		return err
	}

	if srv.Auth != "trusted" {
		t.incusConnectionArgs = nil
		t.incusClient = nil
		return fmt.Errorf("Failed to connect to endpoint %q: not authorized", t.Endpoint)
	}

	// Save the OIDC tokens.
	if authType == incusAPI.AuthenticationMethodOIDC {
		pi, ok := t.incusClient.(*incus.ProtocolIncus)
		if !ok {
			return fmt.Errorf("Server != ProtocolIncus")
		}

		t.OIDCTokens = pi.GetOIDCTokens()
		t.Properties = t.GetProperties()
	}

	t.version = srv.Environment.ServerVersion
	t.isConnected = true
	return nil
}

func (t *InternalIncusTarget) client(ctx context.Context) (*incus.ConnectionArgs, incus.InstanceServer, error) {
	authType := incusAPI.AuthenticationMethodTLS
	if t.TLSClientKey == "" {
		authType = incusAPI.AuthenticationMethodOIDC
	}

	incusConnectionArgs := &incus.ConnectionArgs{
		AuthType:           authType,
		TLSClientKey:       t.TLSClientKey,
		TLSClientCert:      t.TLSClientCert,
		OIDCTokens:         t.OIDCTokens,
		OIDCNonInteractive: true,
		Proxy:              func(r *http.Request) (*url.URL, error) { return nil, nil },
	}

	var serverCert *x509.Certificate
	var err error

	if len(t.ServerCertificate) > 0 {
		serverCert, err = x509.ParseCertificate(t.ServerCertificate)
		if err != nil {
			return nil, nil, err
		}
	}

	// Set expected TLS server certificate if configured and matches the provided trusted fingerprint.
	if serverCert != nil && incusTLS.CertFingerprint(serverCert) == strings.ToLower(strings.ReplaceAll(t.TrustedServerCertificateFingerprint, ":", "")) {
		incusConnectionArgs.TLSServerCert = api.Certificate{Certificate: serverCert}.String()
	}

	client, err := incus.ConnectIncusWithContext(ctx, t.Endpoint, incusConnectionArgs)
	if err != nil {
		return nil, nil, err
	}

	return incusConnectionArgs, client, nil
}

func (t *InternalIncusTarget) DoBasicConnectivityCheck() (api.ExternalConnectivityStatus, *x509.Certificate) {
	status, cert := util.DoBasicConnectivityCheck(t.Endpoint, t.TrustedServerCertificateFingerprint, nil)
	if cert != nil && t.ServerCertificate == nil {
		// We got an untrusted certificate; if one hasn't already been set, add it to this target.
		t.ServerCertificate = cert.Raw
	}

	return status, cert
}

func (t *InternalIncusTarget) Disconnect(ctx context.Context) error {
	if !t.isConnected {
		return fmt.Errorf("Not connected to endpoint %q", t.Endpoint)
	}

	t.incusClient.Disconnect()

	t.incusConnectionArgs = nil
	t.incusClient = nil
	t.isConnected = false
	return nil
}

func (t *InternalIncusTarget) WithAdditionalRootCertificate(rootCert *x509.Certificate) {
	t.ServerCertificate = rootCert.Raw
}

func (t *InternalIncusTarget) SetClientTLSCredentials(key string, cert string) error {
	if t.isConnected {
		return fmt.Errorf("Cannot change client TLS key/cert after connecting")
	}

	t.TLSClientKey = key
	t.TLSClientCert = cert
	return nil
}

func (t *InternalIncusTarget) IsWaitingForOIDCTokens() bool {
	return t.TLSClientKey == "" && t.OIDCTokens == nil
}

func (t *InternalIncusTarget) GetProperties() json.RawMessage {
	content, _ := json.Marshal(t)

	connProperties := api.IncusProperties{}
	_ = json.Unmarshal(content, &connProperties)

	ret, _ := json.Marshal(connProperties)

	return ret
}

func (t *InternalIncusTarget) SetProject(project string) error {
	if !t.isConnected {
		return fmt.Errorf("Cannot change project before connecting")
	}

	t.incusClient = t.incusClient.UseProject(project)

	return nil
}

// SetPostMigrationVMConfig stops the target instance and applies post-migration configuration before restarting it.
func (t *InternalIncusTarget) SetPostMigrationVMConfig(ctx context.Context, i migration.Instance, q migration.QueueEntry) error {
	props := i.Properties
	props.Apply(i.Overrides.InstancePropertiesConfigurable)

	defs, err := properties.Definitions(t.TargetType, t.version)
	if err != nil {
		return err
	}

	nicDefs, err := defs.GetSubProperties(properties.InstanceNICs)
	if err != nil {
		return err
	}

	apiDef, _, err := t.GetInstance(i.GetName())
	if err != nil {
		return fmt.Errorf("Failed to get configuration for instance %q on target %q: %w", i.GetName(), t.GetName(), err)
	}

	if apiDef.Status == "Running" {
		// Stop the instance.
		err = t.StopVM(ctx, i.GetName(), true)
		if err != nil {
			return fmt.Errorf("Failed to stop instance %q on target %q: %w", i.GetName(), t.GetName(), err)
		}
	}

	// Clear migration.stateful=false before starting the VM.
	delete(apiDef.Config, "migration.stateful")

	// Delete any pre-existing NICs.
	for name, dev := range apiDef.Devices {
		if dev["type"] == "nic" {
			delete(apiDef.Devices, name)
		}
	}

	for idx, nic := range props.NICs {
		nicDeviceName := fmt.Sprintf("eth%d", idx)
		netCfg, ok := q.Placement.Networks[nic.HardwareAddress]
		if !ok {
			return fmt.Errorf("No network placement found for NIC %q for instance %q on target %q", nic.HardwareAddress, i.GetName(), t.GetName())
		}

		// Don't inherit any previous config for the NIC.
		apiDef.Devices[nicDeviceName] = map[string]string{}

		switch netCfg.NICType {
		case api.INCUSNICTYPE_BRIDGED, api.INCUSNICTYPE_PHYSICAL:
			network, _, err := t.incusClient.GetNetwork(netCfg.Network)
			if err != nil && !incusAPI.StatusErrorCheck(err, http.StatusNotFound) {
				return err
			}

			if network != nil && network.Config["vlan.ingress"] != "" {
				apiDef.Devices[nicDeviceName]["security.mac_filtering"] = "true"
			}

			// If the nictype is physical, allow either managed type: physical or unmanaged nictype: physical.
			if network != nil && network.Type == string(api.INCUSNICTYPE_PHYSICAL) && netCfg.NICType == api.INCUSNICTYPE_PHYSICAL {
				apiDef.Devices[nicDeviceName]["network"] = netCfg.Network
			} else {
				apiDef.Devices[nicDeviceName]["nictype"] = string(netCfg.NICType)
				apiDef.Devices[nicDeviceName]["parent"] = netCfg.Network
				if netCfg.VlanID != "" {
					if strings.Contains(netCfg.VlanID, ",") {
						apiDef.Devices[nicDeviceName]["vlan.tagged"] = netCfg.VlanID
					} else {
						apiDef.Devices[nicDeviceName]["vlan"] = netCfg.VlanID
					}
				}
			}

		case api.INCUSNICTYPE_MANAGED:
			apiDef.Devices[nicDeviceName]["network"] = netCfg.Network
			if nic.IPv4Address != "" {
				network, _, err := t.incusClient.GetNetwork(netCfg.Network)
				if err != nil {
					return fmt.Errorf("Failed to fetch network configuration from target %q: %w", t.GetName(), err)
				}

				// Don't set ipv4 address for physical networks.
				if slices.Contains([]string{"bridge", "ovn"}, network.Type) {
					ipv4Info, err := nicDefs.Get(properties.InstanceNICIPv4Address)
					if err != nil {
						return err
					}

					apiDef.Devices[nicDeviceName][ipv4Info.Key] = nic.IPv4Address
				}
			}
		}

		// Set a few forced overrides.
		apiDef.Devices[nicDeviceName]["type"] = "nic"
		apiDef.Devices[nicDeviceName]["name"] = nicDeviceName

		hwAddrInfo, err := nicDefs.Get(properties.InstanceNICHardwareAddress)
		if err != nil {
			return err
		}

		apiDef.Devices[nicDeviceName][hwAddrInfo.Key] = nic.HardwareAddress
	}

	// Remove the migration ISO image.
	delete(apiDef.Devices, util.WorkerVolume(i.GetArchitecture()))
	apiDef.Profiles = []string{"default"}

	if !util.InTestingMode() {
		// Unset user.migration keys.
		for k := range apiDef.Config {
			if strings.HasPrefix(k, "user.migration.") {
				apiDef.Config[k] = ""
			}
		}
	}

	// Handle RHEL (and derivative) specific completion steps.
	osType := i.GetOSType(true)
	distro, distroVer := i.GetDistribution(true)
	if osType != osinfo.Linux {
		apiDef.Config["image.os"] = string(osType)
	} else {
		apiDef.Config["image.os"] = string(distro)
	}

	apiDef.Config["image.release"] = distroVer
	supportsVioSCSI, _, _ := osinfo.GetOSQemuCompatibility(osType, distro, distroVer)
	needsAgentDisk := (osType == api.OSTYPE_LINUX && distro.IsRHELDerivative()) || osType == api.OSTYPE_WINDOWS

	if !supportsVioSCSI {
		apiDef.Devices["root"]["io.bus"] = "virtio-blk"
	}

	if needsAgentDisk {
		apiDef.Devices["agent"] = map[string]string{
			"type":   "disk",
			"source": "agent:config",
		}
	}

	// Set the instance's UUID copied from the source.
	apiDef.Config["volatile.uuid"] = props.UUID.String()
	apiDef.Config["volatile.uuid.generation"] = props.UUID.String()

	// Drop tags recorded by an earlier migration, as their indexes may no longer match the current ones.
	for k := range apiDef.Config {
		if strings.HasPrefix(k, migration.SDNTagsKeyPrefix+".") || strings.HasPrefix(k, migration.TagsKeyPrefix+".") {
			delete(apiDef.Config, k)
		}
	}

	// Record the SDN tags imported from the source.
	maps.Copy(apiDef.Config, i.SDNTagConfig())

	// Record the tags imported from the source.
	maps.Copy(apiDef.Config, i.TagConfig())

	// Apply CPU and memory limits.
	for name, info := range defs.GetAll() {
		switch name {
		case properties.InstanceCPUs:
			apiDef.Config[info.Key] = fmt.Sprintf("%d", props.CPUs)
		case properties.InstanceMemory:
			apiDef.Config[info.Key] = fmt.Sprintf("%dB", props.Memory)
		case properties.InstanceLegacyBoot:
			apiDef.Config[info.Key] = strconv.FormatBool(props.LegacyBoot)
		case properties.InstanceSecureBoot:
			apiDef.Config[info.Key] = strconv.FormatBool(props.SecureBoot)
		}
	}

	if i.Properties.TPM {
		apiDef.Config["migration.stateful"] = "false"
		apiDef.Devices["vtpm"] = map[string]string{
			"type": "tpm",
			"path": "/dev/tpm0",
		}
	}

	if i.Properties.LegacyBoot {
		secBootInfo, err := defs.Get(properties.InstanceSecureBoot)
		if err != nil {
			return err
		}

		apiDef.Config[secBootInfo.Key] = "false"
	}

	// Update the instance in Incus.
	op, err := t.UpdateInstance(i.GetName(), apiDef.Writable(), "")
	if err != nil {
		return fmt.Errorf("Failed to update instance %q on target %q: %w", i.GetName(), t.GetName(), err)
	}

	err = op.WaitContext(ctx)
	if err != nil && !incusAPI.StatusErrorCheck(err, http.StatusNotFound) {
		return fmt.Errorf("Failed to wait for update to instance %q on target %q: %w", i.GetName(), t.GetName(), err)
	}

	// Only start the VM if it was initially running.
	if q.Placement.Running {
		err := t.StartVM(ctx, i.GetName())
		if err != nil {
			return fmt.Errorf("Failed to start instance %q on target %q: %w", i.GetName(), t.GetName(), err)
		}
	}

	return nil
}

func (t *InternalIncusTarget) fillInitialProperties(instance incusAPI.InstancesPost, inst migration.Instance, storagePool string, defs properties.RawPropertySet[api.TargetType]) (incusAPI.InstancesPost, error) {
	diskDefs, err := defs.GetSubProperties(properties.InstanceDisks)
	if err != nil {
		return incusAPI.InstancesPost{}, err
	}

	p := inst.Properties
	p.Apply(inst.Overrides.InstancePropertiesConfigurable)
	osType := inst.GetOSType(true)

	instance.Config = map[string]string{}
	for name, info := range defs.GetAll() {
		switch name {
		case properties.InstanceCPUs:
			instance.Config[info.Key] = "2"
		case properties.InstanceMemory:
			instance.Config[info.Key] = "4GiB"
			if p.SupportsBackgroundImport() || osType == api.OSTYPE_WINDOWS {
				instance.Config[info.Key] = "8GiB"
			}

		case properties.InstanceLegacyBoot:
			instance.Config[info.Key] = "false"
		case properties.InstanceSecureBoot:
			instance.Config[info.Key] = "false"
		case properties.InstanceArchitecture:
			instance.Config[info.Key] = p.Architecture
			instance.Architecture = p.Architecture
		case properties.InstanceDescription:
			instance.Config[info.Key] = p.Description
			instance.Description = p.Description
		case properties.InstanceOSDescription:
			instance.Config[info.Key] = p.OSDescription
			if p.OSDescription == "" {
				instance.Config[info.Key] = p.OSTemplate
			}
		}
	}

	// The worker is always linux.
	instance.Config["image.os"] = string(api.OSTYPE_LINUX)

	// Fallback to x86_64 if no architecture property was found.
	if p.Architecture == "" {
		info, err := defs.Get(properties.InstanceArchitecture)
		if err != nil {
			return incusAPI.InstancesPost{}, err
		}

		instance.Config[info.Key] = osarch.ArchitectureDefault
		instance.Architecture = instance.Config[info.Key]
	}

	// Set default description if no description property was found.
	if p.Description == "" {
		info, err := defs.Get(properties.InstanceDescription)
		if err != nil {
			return incusAPI.InstancesPost{}, err
		}

		instance.Config[info.Key] = "Auto-imported from VMware"
		instance.Description = instance.Config[info.Key]
	}

	if len(p.Disks) == 0 {
		return incusAPI.InstancesPost{}, fmt.Errorf("Instance missing root disk")
	}

	sizeDef, err := diskDefs.Get(properties.InstanceDiskCapacity)
	if err != nil {
		return incusAPI.InstancesPost{}, err
	}

	instance.Devices = map[string]map[string]string{
		"root": {
			"path":                  "/",
			"pool":                  storagePool,
			"type":                  "disk",
			"user.migration_source": p.Disks[0].Name,
			sizeDef.Key:             strconv.Itoa(int(p.Disks[0].Capacity)) + "B",
		},
	}

	return instance, nil
}

func (t *InternalIncusTarget) CreateVMDefinition(instanceDef migration.Instance, usedNetworks migration.Networks, q migration.QueueEntry, fingerprint string, endpoint string, targetNetwork api.MigrationNetworkPlacement) (incusAPI.InstancesPost, error) {
	// Note -- We don't set any VM-specific NICs yet, and rely on the default profile to provide network connectivity during the migration process.
	// Final network setup will be performed just prior to restarting into the freshly migrated VM.

	ret := incusAPI.InstancesPost{
		Name: instanceDef.GetName(),
		Source: incusAPI.InstanceSource{
			Type: "none",
		},
		Type: incusAPI.InstanceTypeVM,
	}

	props := instanceDef.Properties
	props.Apply(instanceDef.Overrides.InstancePropertiesConfigurable)

	defs, err := properties.Definitions(t.TargetType, t.version)
	if err != nil {
		return incusAPI.InstancesPost{}, err
	}

	if len(instanceDef.Properties.Disks) < 1 {
		return incusAPI.InstancesPost{}, fmt.Errorf("Instance %q has no disks", props.Location)
	}

	rootDisk := instanceDef.Properties.Disks[0]
	ret, err = t.fillInitialProperties(ret, instanceDef, q.Placement.StoragePools[rootDisk.Name], defs)
	if err != nil {
		return incusAPI.InstancesPost{}, err
	}

	hwaddrs := []string{}
	for _, nic := range instanceDef.Properties.NICs {
		hwaddrs = append(hwaddrs, nic.HardwareAddress)
	}

	// Set migration.stateful = false during migration.
	ret.Config["migration.stateful"] = "false"

	// This config key will persist to indicate that this VM was migrated through migration manager.
	ret.Config["user.migration_source"] = instanceDef.Source

	ret.Config["user.migration.hwaddrs"] = strings.Join(hwaddrs, " ")
	ret.Config["user.migration.source_type"] = "VMware"
	ret.Config["user.migration.source"] = instanceDef.Source
	ret.Config["user.migration.token"] = q.SecretToken.String()
	ret.Config["user.migration.fingerprint"] = fingerprint
	ret.Config["user.migration.endpoint"] = endpoint
	ret.Config["user.migration.uuid"] = instanceDef.UUID.String()

	if targetNetwork != (api.MigrationNetworkPlacement{}) {
		ret.Devices["eth0"] = map[string]string{"name": "eth0", "type": "nic"}
		if targetNetwork.NICType == api.INCUSNICTYPE_MANAGED {
			ret.Devices["eth0"]["network"] = targetNetwork.Network
		} else {
			network, _, err := t.incusClient.GetNetwork(targetNetwork.Network)
			if err != nil && !incusAPI.StatusErrorCheck(err, http.StatusNotFound) {
				return incusAPI.InstancesPost{}, fmt.Errorf("Failed to check target network details for %q: %w", targetNetwork.Network, err)
			}

			if network != nil && network.Config["vlan.ingress"] != "" {
				ret.Devices["eth0"]["security.mac_filtering"] = "true"
			}

			ret.Devices["eth0"]["nictype"] = string(targetNetwork.NICType)
			ret.Devices["eth0"]["parent"] = targetNetwork.Network
			if targetNetwork.VlanID != "" {
				if strings.Contains(targetNetwork.VlanID, ",") {
					ret.Devices["eth0"]["vlan.tagged"] = targetNetwork.VlanID
				} else {
					ret.Devices["eth0"]["vlan"] = targetNetwork.VlanID
				}
			}
		}
	}

	return ret, nil
}

func (t *InternalIncusTarget) CreateNewVM(ctx context.Context, instDef migration.Instance, apiDef incusAPI.InstancesPost, placement api.Placement, bootISOImage string) (func(context.Context) error, func(t Target), error) {
	reverter := revert.New()
	defer reverter.Fail()

	if len(instDef.Properties.Disks) < 1 {
		return nil, nil, fmt.Errorf("Instance %q has no disks", instDef.Properties.Location)
	}

	rootPool := placement.StoragePools[instDef.Properties.Disks[0].Name]
	// Attach bootable ISO to run migration of this VM.
	apiDef.Devices[util.WorkerVolume(instDef.GetArchitecture())] = map[string]string{
		"type":          "disk",
		"pool":          rootPool,
		"source":        bootISOImage,
		"boot.priority": "10",
		"readonly":      "true",
		"io.bus":        "virtio-blk",
	}

	// Create the instance.
	op, err := t.incusClient.CreateInstance(apiDef)
	if err != nil {
		return nil, nil, err
	}

	cleanup := func(t Target) {
		err := t.CleanupVM(context.Background(), apiDef.Name, true)
		if err != nil {
			slog.Error("Failed to clean up instance after error", slog.String("name", apiDef.Name), slog.Any("error", err))
		}
	}

	return op.WaitContext, cleanup, nil
}

func (t *InternalIncusTarget) SetupVM(ctx context.Context, instDef migration.Instance, apiDef incusAPI.InstancesPost, placement api.Placement) error {
	reverter := revert.New()
	defer reverter.Fail()
	props := instDef.Properties
	props.Apply(instDef.Overrides.InstancePropertiesConfigurable)
	// After the scheduler places the instance, get its target and create storage volumes on that member.
	if len(props.Disks) > 1 {
		instInfo, etag, err := t.incusClient.GetInstance(apiDef.Name)
		if err != nil {
			return err
		}

		tgtClient := t.incusClient.UseTarget(instInfo.Location)
		defaultDiskDef := map[string]string{
			"type":      "disk",
			"dependent": "true",
		}

		// Create volumes for the remaining disks.
		for i, disk := range props.Disks[1:] {
			if !disk.Supported {
				continue
			}

			storagePool := placement.StoragePools[disk.Name]
			defaultDiskDef["pool"] = storagePool
			diskKey := fmt.Sprintf("disk%d", i+1)
			diskName := apiDef.Name + "-" + diskKey

			// Clean up storage volumes that don't get attached to an instance.
			reverter.Add(func() {
				log := slog.With(slog.String("volume", diskName), slog.String("pool", storagePool), slog.String("instance", instInfo.Name), slog.String("target", t.GetName()))
				ctx, cancel := context.WithTimeout(context.Background(), t.Timeout())
				defer cancel()
				_, c, err := t.client(ctx)
				if err != nil {
					log.Error("Failed to get client", slog.Any("error", err))
					return
				}

				c = c.UseProject(placement.TargetProject)
				c = c.UseTarget(instInfo.Location)
				defer c.Disconnect()
				err = c.DeleteStoragePoolVolume(storagePool, "custom", diskName)
				if err != nil {
					log.Error("Failed to clean up storage volume after error", slog.Any("error", err))
					return
				}
			})

			err := tgtClient.CreateStoragePoolVolume(storagePool, incusAPI.StorageVolumesPost{
				StorageVolumePut: incusAPI.StorageVolumePut{
					Description: fmt.Sprintf("Migrated disk (%s)", disk.Name),
					Config: map[string]string{
						"size": fmt.Sprintf("%dB", disk.Capacity),
					},
				},
				Name:        diskName,
				Type:        "custom",
				ContentType: "block",
			})
			if err != nil {
				return err
			}

			instInfo.Devices[diskKey] = map[string]string{}
			for k, v := range defaultDiskDef {
				instInfo.Devices[diskKey][k] = v
			}

			instInfo.Devices[diskKey]["user.migration_source"] = disk.Name
			instInfo.Devices[diskKey]["source"] = diskName
		}

		op, err := tgtClient.UpdateInstance(instInfo.Name, instInfo.InstancePut, etag)
		if err != nil {
			return err
		}

		err = op.WaitContext(ctx)
		if err != nil {
			return err
		}
	}

	reverter.Success()

	return nil
}

// CleanupVM fully deletes the VM and all of its volumes.
func (t *InternalIncusTarget) CleanupVM(ctx context.Context, name string, requireWorkerVolume bool) error {
	names, err := t.GetInstanceNames()
	if err != nil {
		return fmt.Errorf("Failed to get instance names: %w", err)
	}

	if !slices.Contains(names, name) {
		return nil
	}

	instInfo, _, err := t.GetInstance(name)
	if err != nil {
		return fmt.Errorf("Failed to get target instance %q config: %w", name, err)
	}

	// If the VM doesn't have the config key `user.migration_source` then assume it is not managed by Migration Manager.
	if instInfo.Config["user.migration_source"] == "" {
		return nil
	}

	// If requireWorkerVolume is set, ensure the worker volume is attached to the VM before attempting to delete it.
	if requireWorkerVolume && instInfo.Devices[util.WorkerVolume(instInfo.Architecture)] == nil {
		return nil
	}

	if instInfo.Status == "Running" {
		err := t.StopVM(ctx, name, true)
		if err != nil {
			return fmt.Errorf("Failed to stop target instance %q: %w", name, err)
		}
	}

	op, err := t.incusClient.DeleteInstance(name)
	if err != nil {
		return fmt.Errorf("Failed to send delete request for instance %q: %w", name, err)
	}

	err = op.WaitContext(ctx)
	if err != nil {
		return fmt.Errorf("Failed to wait for delete operation for instance %q: %w", name, err)
	}

	volsByPool := map[string]map[string]bool{}
	for _, dev := range instInfo.Devices {
		if dev["type"] == "disk" && dev["user.migration_source"] != "" && dev["source"] != "" && dev["pool"] != "" {
			if volsByPool[dev["pool"]] == nil {
				volsByPool[dev["pool"]] = map[string]bool{}
			}

			volsByPool[dev["pool"]][dev["source"]] = true
		}
	}

	tgtClient := t.incusClient.UseTarget(instInfo.Location)
	for pool, volsByName := range volsByPool {
		volNames, err := tgtClient.GetStoragePoolVolumeNames(pool)
		if err != nil {
			return fmt.Errorf("Failed to find %q volumes for instance %q: %w", pool, name, err)
		}

		for _, vol := range volNames {
			if volsByName[vol] {
				err := tgtClient.DeleteStoragePoolVolume(pool, "custom", vol)
				if err != nil {
					return fmt.Errorf("Failed to delete instance %q storage volume %q on pool %q: %w", name, vol, pool, err)
				}
			}
		}
	}

	return nil
}

func (t *InternalIncusTarget) DeleteVM(ctx context.Context, name string) error {
	op, err := t.incusClient.DeleteInstance(name)
	if err != nil {
		return err
	}

	return op.WaitContext(ctx)
}

func (t *InternalIncusTarget) StartVM(ctx context.Context, name string) error {
	req := incusAPI.InstanceStatePut{
		Action:   "start",
		Timeout:  -1,
		Force:    false,
		Stateful: false,
	}

	op, err := t.incusClient.UpdateInstanceState(name, req, "")
	if err != nil {
		return err
	}

	return op.WaitContext(ctx)
}

func (t *InternalIncusTarget) StopVM(ctx context.Context, name string, force bool) error {
	req := incusAPI.InstanceStatePut{
		Action:   "stop",
		Timeout:  -1,
		Force:    force,
		Stateful: false,
	}

	op, err := t.incusClient.UpdateInstanceState(name, req, "")
	if err != nil {
		return err
	}

	return op.WaitContext(ctx)
}

func (t *InternalIncusTarget) PushFile(instanceName string, file string, destDir string) error {
	fi, err := os.Lstat(file)
	if err != nil {
		return err
	}

	// Resolve symlinks if needed.
	actualFile := file
	if fi.Mode()&os.ModeSymlink != 0 {
		actualFile, err = os.Readlink(file)
		if err != nil {
			return err
		}
	}

	f, err := os.Open(actualFile)
	if err != nil {
		return err
	}

	args := incus.InstanceFileArgs{
		UID:     0,
		GID:     0,
		Mode:    0o755,
		Type:    "file",
		Content: f,
	}

	// It can take a while for incus-agent to start when booting a VM, so retry for up to two minutes.
	for i := 0; i < 120; i++ {
		err = t.incusClient.CreateInstanceFile(instanceName, filepath.Join(destDir, filepath.Base(file)), args)

		if err == nil {
			// Pause a second before returning to allow things time to settle.
			time.Sleep(time.Second * 1)
			return nil
		}

		time.Sleep(time.Second * 1)
		args.Content, _ = os.Open(actualFile)
	}

	return err
}

// CheckIncusAgent repeatedly calls Exec on the instance until the context errors out, or the exec succeeds.
func (t *InternalIncusTarget) CheckIncusAgent(ctx context.Context, instanceName string) error {
	ctx, cancel := context.WithTimeout(ctx, t.Timeout())
	defer cancel()

	var err error
	for ctx.Err() == nil {
		var state *incusAPI.InstanceState
		state, _, err = t.incusClient.GetInstanceState(instanceName)

		// If there is no error, then check for agent status.
		if err == nil && state != nil {
			// Start the instance if it hasn't started for some reason.
			if state.StatusCode != incusAPI.Running {
				err = t.StartVM(ctx, instanceName)
				if err != nil {
					return fmt.Errorf("Failed to start instance %q: %w", instanceName, err)
				}
			}

			// If there are processes, then infer that the agent is running and exit.
			if state.Processes > 0 {
				return nil
			}
		}

		if incusAPI.StatusErrorCheck(err, http.StatusNotFound) {
			return fmt.Errorf("Instance failed to appear: %w", err)
		}

		// Sleep 1s to avoid spamming the agent.
		time.Sleep(time.Second)
	}

	// If we got here, then Exec still did not complete successfully, so return the error.
	if err != nil {
		return fmt.Errorf("Instance failed to start: %w", err)
	}

	return fmt.Errorf("Instance failed to start: %w", ctx.Err())
}

func (t *InternalIncusTarget) Exec(ctx context.Context, instanceName string, cmd []string) error {
	req := incusAPI.InstanceExecPost{
		Command:     cmd,
		WaitForWS:   true,
		Interactive: false,
	}

	args := incus.InstanceExecArgs{}

	op, err := t.incusClient.ExecInstance(instanceName, req, &args)
	if err != nil {
		return err
	}

	return op.WaitContext(ctx)
}

func (t *InternalIncusTarget) GetInstanceNames() ([]string, error) {
	return t.incusClient.GetInstanceNames(incusAPI.InstanceTypeAny)
}

func (t *InternalIncusTarget) GetInstance(name string) (*incusAPI.Instance, string, error) {
	return t.incusClient.GetInstance(name)
}

func (t *InternalIncusTarget) GetNetworkNames() ([]string, error) {
	return t.incusClient.GetNetworkNames()
}

func (t *InternalIncusTarget) UpdateInstance(name string, instanceDef incusAPI.InstancePut, ETag string) (incus.Operation, error) {
	return t.incusClient.UpdateInstance(name, instanceDef, ETag)
}

func (t *InternalIncusTarget) GetStoragePoolVolumeNames(pool string) ([]string, error) {
	return t.incusClient.GetStoragePoolVolumeNames(pool)
}

func (t *InternalIncusTarget) CreateStoragePoolVolumeFromBackup(ctx context.Context, poolName string, backupFilePath string, architecture string, volumeName string) error {
	pool, _, err := t.incusClient.GetStoragePool(poolName)
	if err != nil {
		return err
	}

	s, _, err := t.incusClient.GetServer()
	if err != nil {
		return err
	}

	poolIsShared := false
	for _, driver := range s.Environment.StorageSupportedDrivers {
		if driver.Name == pool.Driver {
			poolIsShared = driver.Remote
			break
		}
	}

	// Use all the target parameters in the file name in case other worker images are being concurrently created.
	backupName := filepath.Join(util.CachePath(), fmt.Sprintf("%s%s_%s_%s_%s_worker.tar.gz", sys.WorkerImageBuildPrefix, t.GetName(), pool.Name, architecture, version.GoVersion()))
	err = createIncusBackup(ctx, backupName, backupFilePath, pool, volumeName)
	if err != nil {
		return err
	}

	// remove the backup file after writing the image.
	defer func() { _ = os.RemoveAll(backupName) }()

	// If the pool is a shared pool or the incus server is not clustered,
	// we only need to create the volume once.
	ops := []incus.Operation{}
	if poolIsShared || !t.incusClient.IsClustered() {
		f, err := os.Open(backupName)
		if err != nil {
			return err
		}

		createArgs := incus.StorageVolumeBackupArgs{BackupFile: f, Name: volumeName}
		op, err := t.incusClient.CreateStoragePoolVolumeFromBackup(poolName, createArgs)
		if err != nil {
			return err
		}

		ops = append(ops, op)
	} else {
		// If the pool is local-only, we have to create the volume for each member.
		members, err := t.incusClient.GetClusterMemberNames()
		if err != nil {
			return err
		}

		ops = make([]incus.Operation, 0, len(members))
		for _, member := range members {
			f, err := os.Open(backupName)
			if err != nil {
				return err
			}

			createArgs := incus.StorageVolumeBackupArgs{BackupFile: f, Name: volumeName}
			target := t.incusClient.UseTarget(member)
			op, err := target.CreateStoragePoolVolumeFromBackup(poolName, createArgs)
			if err != nil {
				return err
			}

			ops = append(ops, op)
		}
	}

	for _, op := range ops {
		err = op.WaitContext(ctx)
		if err != nil && !incusAPI.StatusErrorCheck(err, http.StatusNotFound) {
			return err
		}
	}

	return nil
}

func (t *InternalIncusTarget) CreateStoragePoolVolumeFromISO(poolName string, isoFilePath string) ([]incus.Operation, error) {
	pool, _, err := t.incusClient.GetStoragePool(poolName)
	if err != nil {
		return nil, err
	}

	s, _, err := t.incusClient.GetServer()
	if err != nil {
		return nil, err
	}

	poolIsShared := false
	for _, driver := range s.Environment.StorageSupportedDrivers {
		if driver.Name == pool.Driver {
			poolIsShared = driver.Remote
			break
		}
	}

	if poolIsShared || !t.incusClient.IsClustered() {
		file, err := os.Open(isoFilePath)
		if err != nil {
			return nil, err
		}

		createArgs := incus.StorageVolumeBackupArgs{
			BackupFile: file,
			Name:       filepath.Base(isoFilePath),
		}

		op, err := t.incusClient.CreateStoragePoolVolumeFromISO(poolName, createArgs)
		if err != nil {
			return nil, err
		}

		return []incus.Operation{op}, nil
	}

	// If the pool is local-only, we have to create the volume for each member.
	members, err := t.incusClient.GetClusterMemberNames()
	if err != nil {
		return nil, err
	}

	ops := make([]incus.Operation, 0, len(members))
	for _, member := range members {
		file, err := os.Open(isoFilePath)
		if err != nil {
			return nil, err
		}

		createArgs := incus.StorageVolumeBackupArgs{BackupFile: file, Name: filepath.Base(isoFilePath)}

		target := t.incusClient.UseTarget(member)
		op, err := target.CreateStoragePoolVolumeFromISO(poolName, createArgs)
		if err != nil {
			return nil, err
		}

		ops = append(ops, op)
	}

	return ops, nil
}

type backupIndexFile struct {
	Name    string         `yaml:"name"`
	Backend string         `yaml:"backend"`
	Pool    string         `yaml:"pool"`
	Type    string         `yaml:"type"`
	Config  map[string]any `yaml:"config"`
}

// createIncusBackup creates a backup tarball at backupPath with the given imagePath, for the given pool.
func createIncusBackup(ctx context.Context, backupPath string, imagePath string, pool *incusAPI.StoragePool, volumeName string) error {
	imgFile, err := os.Open(imagePath)
	if err != nil {
		return err
	}

	// Make sure the file exists.
	imgInfo, err := imgFile.Stat()
	if err != nil {
		return err
	}

	dir := filepath.Dir(backupPath)

	// Create a temporary directory to build the backup image.
	tmpDir, err := os.MkdirTemp(dir, sys.WorkerImageBuildPrefix)
	if err != nil {
		return err
	}

	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Create the backup directory.
	err = os.Mkdir(filepath.Join(tmpDir, "backup"), 0o700)
	if err != nil {
		return err
	}

	// Create the backup volume.
	volumePath := filepath.Join(tmpDir, "backup", "volume.img")
	volumeFile, err := os.Create(volumePath)
	if err != nil {
		return err
	}

	defer volumeFile.Close()
	_, err = io.Copy(volumeFile, imgFile)
	if err != nil {
		return err
	}

	volCfg := map[string]string{
		"size":            fmt.Sprintf("%dB", imgInfo.Size()),
		"security.shared": "true",
	}

	if pool.Driver == "lvmcluster" {
		volCfg["block.type"] = "raw"
	}

	// Create the backup index file.
	index := backupIndexFile{
		Name:    volumeName,
		Backend: pool.Driver,
		Pool:    pool.Name,
		Type:    "custom",
		Config: map[string]any{
			"volume": incusAPI.StorageVolume{
				StorageVolumePut: incusAPI.StorageVolumePut{
					Config:      volCfg,
					Description: "Temporary image for the migration-manager worker",
				},
				Name:        volumeName,
				Type:        "custom",
				ContentType: "block",
			},
		},
	}

	indexYaml, err := yaml.Marshal(index)
	if err != nil {
		return err
	}

	indexPath := filepath.Join(tmpDir, "backup", "index.yaml")
	indexFile, err := os.Create(indexPath)
	if err != nil {
		return err
	}

	defer indexFile.Close()
	_, err = indexFile.Write(indexYaml)
	if err != nil {
		return err
	}

	return util.CreateTarball(ctx, backupPath, filepath.Join(tmpDir, "backup"))
}

type IncusDetails struct {
	Name               string
	Projects           []string
	StoragePools       []string
	NetworksByProject  map[string][]incusAPI.Network
	InstancesByProject map[string][]string
}

// GetDetails fetches top-level details about the entities that exist on the target.
func (t *InternalIncusTarget) GetDetails(ctx context.Context) (*IncusDetails, error) {
	if !t.isConnected {
		return nil, fmt.Errorf("Not connected to endpoint %q", t.Endpoint)
	}

	projects, err := t.incusClient.GetProjectNames()
	if err != nil {
		return nil, err
	}

	pools, err := t.incusClient.GetStoragePoolNames()
	if err != nil {
		return nil, err
	}

	networksByProject := map[string][]incusAPI.Network{}
	for _, p := range projects {
		client := t.incusClient.UseProject(p)
		networks, err := client.GetNetworks()
		if err != nil {
			return nil, err
		}

		networksByProject[p] = networks
	}

	instancesByProject := map[string][]string{}
	for _, p := range projects {
		client := t.incusClient.UseProject(p)
		instances, err := client.GetInstanceNames(incusAPI.InstanceTypeAny)
		if err != nil {
			return nil, err
		}

		instancesByProject[p] = instances
	}

	return &IncusDetails{
		Name:               t.GetName(),
		Projects:           projects,
		StoragePools:       pools,
		NetworksByProject:  networksByProject,
		InstancesByProject: instancesByProject,
	}, nil
}

func CanPlaceInstance(ctx context.Context, info *IncusDetails, q migration.QueueEntry, inst api.Instance, batch api.Batch) error {
	placement := q.Placement
	if info == nil {
		return fmt.Errorf("Target %q does not exist", placement.TargetName)
	}

	if info.Name != placement.TargetName {
		return fmt.Errorf("Expected target %q but got %q", placement.TargetName, info.Name)
	}

	if !slices.Contains(info.Projects, placement.TargetProject) {
		return fmt.Errorf("Project %q does not exist on target %q", placement.TargetProject, info.Name)
	}

	instanceExists := slices.Contains(info.InstancesByProject[placement.TargetProject], inst.GetName())
	importDone := q.MigrationStatus == api.MIGRATIONSTATUS_WORKER_DONE
	if !importDone && instanceExists {
		return fmt.Errorf("Instance already exists with name %q on target %q in project %q", inst.GetName(), info.Name, placement.TargetProject)
	}

	if importDone && !instanceExists {
		return fmt.Errorf("Could not find instance with name %q on target %q in project %q", inst.GetName(), info.Name, placement.TargetProject)
	}

	for _, netCfg := range batch.Defaults.MigrationNetwork {
		if placement.TargetName == netCfg.Target && placement.TargetProject == netCfg.TargetProject {
			i := slices.IndexFunc(info.NetworksByProject[placement.TargetProject], func(n incusAPI.Network) bool {
				return n.Name == netCfg.Network
			})

			if i == -1 {
				return fmt.Errorf("Migration network %q not found in project %q of target %q", netCfg.Network, netCfg.TargetProject, netCfg.Target)
			}

			network := info.NetworksByProject[placement.TargetProject][i]
			if !network.Managed && netCfg.NICType == api.INCUSNICTYPE_MANAGED {
				return fmt.Errorf("Target migration network %q is not a managed network", network.Name)
			}

			if network.Managed && network.Type != "bridge" && (netCfg.NICType == api.INCUSNICTYPE_BRIDGED || netCfg.NICType == api.INCUSNICTYPE_PHYSICAL) {
				return fmt.Errorf("Target migration network %q expects nictype %q, not %q", network.Name, api.INCUSNICTYPE_MANAGED, netCfg.NICType)
			}
		}
	}

	for hwaddr, targetNet := range placement.Networks {
		var instNIC api.InstancePropertiesNIC
		for _, nic := range inst.NICs {
			if nic.HardwareAddress == hwaddr {
				instNIC = nic
				break
			}
		}

		var exists bool
		for _, n := range info.NetworksByProject[placement.TargetProject] {
			exists = n.Name == targetNet.Network
			if exists && targetNet.NICType == api.INCUSNICTYPE_MANAGED && slices.Contains([]string{"bridge", "ovn"}, n.Type) && instNIC.IPv4Address != "" && n.Config["ipv4.address"] != "" {
				ip := net.ParseIP(instNIC.IPv4Address)
				if ip == nil {
					return fmt.Errorf("Failed to parse instance NIC %q IP %q", instNIC.Location, instNIC.IPv4Address)
				}

				_, cidr, err := net.ParseCIDR(n.Config["ipv4.address"])
				if err != nil {
					return fmt.Errorf("Failed to parse target network %q subnet %q: %w", n.Name, n.Config["ipv4.address"], err)
				}

				if !cidr.Contains(ip) {
					return fmt.Errorf("Target network %q does not contain IP %q in subnet %q", n.Name, instNIC.IPv4Address, n.Config["ipv4.address"])
				}
			}

			if exists {
				if !n.Managed && targetNet.NICType == api.INCUSNICTYPE_MANAGED {
					return fmt.Errorf("Target network %q is not a managed network", n.Name)
				}

				if n.Managed {
					isInvalidType := false
					switch targetNet.NICType {
					case api.INCUSNICTYPE_BRIDGED:
						isInvalidType = n.Type != "bridge"
					case api.INCUSNICTYPE_PHYSICAL:
						isInvalidType = n.Type != "bridge" && n.Type != "physical"
					}

					if isInvalidType {
						return fmt.Errorf("Target network %q expects nictype %q, not %q", n.Name, api.INCUSNICTYPE_MANAGED, targetNet.NICType)
					}
				}

				break
			}
		}

		if !exists {
			return fmt.Errorf("No network found with name %q on target %q in project %q", targetNet.Network, info.Name, placement.TargetProject)
		}
	}

	for _, pool := range placement.StoragePools {
		if !slices.Contains(info.StoragePools, pool) {
			return fmt.Errorf("No Storage pool found with name %q on target %q in project %q", pool, info.Name, placement.TargetProject)
		}
	}

	return nil
}
