// Copyright Cozystack Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Contract: rendered `machine:` section semantics for the cozystack
// and generic charts. Pins user-facing behaviour of every field that
// the chart emits under machine.* — type, nodeLabels, kubelet,
// sysctls, kernel modules, certSANs, files, install — across the
// chart × schema × machineType matrix.
//
// As with contract_cluster_test.go, the cozystack and generic charts
// diverge sharply in this area: cozystack ships a heavy opinionated
// default set (sysctls, kernel modules, hardcoded files, install.image
// pinned to a published Talos build, machine-level certSANs with
// 127.0.0.1), while generic emits the bare minimum (machine.type,
// kubelet.nodeIP, install.disk). Tests below pin both shapes.

package engine

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"gopkg.in/yaml.v3"
)

// === Shared contracts (both charts, both schemas, both machine types) ===

// Contract: machine.type always matches the rendered template name.
// templates/controlplane.yaml emits `type: controlplane`,
// templates/worker.yaml emits `type: worker`. A regression that swaps
// the two would render every node config with the wrong machine type
// — a Talos hard-fail on apply.
func TestContract_Machine_Type_MatchesTemplate(t *testing.T) {
	for _, cell := range allCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			if cell.templateFile == controlplaneTpl {
				assertContains(t, out, "type: controlplane")
			} else {
				assertContains(t, out, "type: worker")
			}
		})
	}
}

// Contract: kubelet.nodeIP.validSubnets is always emitted (controls
// which IP kubelet advertises). The list comes either from
// values.advertisedSubnets (when set) or from the discovery fallback
// (subnet of the IPv4-default-gateway-bearing link). Empty discovery
// + empty advertisedSubnets is a chart-level fail with a guidance
// message — pinned in contract_errors_test.go.
//
// renderChartTemplate injects testAdvertisedSubnet so this test
// exercises the explicit-values branch.
func TestContract_Machine_Kubelet_NodeIPValidSubnets(t *testing.T) {
	for _, cell := range allCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, "kubelet:")
			assertContains(t, out, "nodeIP:")
			assertContains(t, out, "validSubnets:")
			assertContains(t, out, "- "+testAdvertisedSubnet)
		})
	}
}

// Contract: install.disk is always emitted, sourced from
// talm.discovered.system_disk_name. With offline lookup the helper
// returns an empty string, but the chart still emits the key with a
// quoted empty value. The contract is "this key is present"; the
// resolved value depends on discovery state and is exercised
// elsewhere.
func TestContract_Machine_Install_DiskAlwaysEmitted(t *testing.T) {
	for _, cell := range allCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, "install:")
			assertContains(t, out, "disk:")
		})
	}
}

// === Controlplane-only contracts ===

// Contract: cozystack controlplane templates emit `nodeLabels` with a
// `$patch: delete` directive removing the
// `node.kubernetes.io/exclude-from-external-load-balancers` label
// that Kubernetes adds by default. This is required for cozystack's
// VIP / external-LB topology — the label otherwise pins the LB target
// off the control-plane and breaks single-node / VIP setups.
//
// Worker templates never emit nodeLabels.
func TestContract_Machine_NodeLabels_PatchDelete_Cozystack(t *testing.T) {
	for _, cell := range cozystackControlplaneCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, "nodeLabels:")
			assertContains(t, out, "node.kubernetes.io/exclude-from-external-load-balancers:")
			assertContains(t, out, "$patch: delete")
		})
	}
}

// Contract: generic chart never emits nodeLabels (it does not have
// the cozystack-specific exclude-from-LB removal). Pinning the
// absence prevents accidental copy-paste from cozystack into generic.
func TestContract_Machine_NodeLabels_AbsentOnGeneric(t *testing.T) {
	for _, cell := range genericCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertNotContains(t, out, "nodeLabels:")
			assertNotContains(t, out, "exclude-from-external-load-balancers")
		})
	}
}

// Contract: nodeLabels never appears on worker templates (cozystack
// or generic). Worker nodes do not need the LB-exclusion patch.
func TestContract_Machine_NodeLabels_AbsentOnWorker(t *testing.T) {
	for _, cell := range allWorkerCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertNotContains(t, out, "nodeLabels:")
		})
	}
}

// === cozystack-only contracts ===

// Contract: cozystack pins kubelet extraConfig with cpuManagerPolicy:
// static and maxPods: 512. These are cozystack-specific defaults
// chosen for production density / DPDK-style workloads. A regression
// here silently changes pod-density limits cluster-wide.
func TestContract_Machine_Kubelet_ExtraConfig_Cozystack(t *testing.T) {
	for _, cell := range cozystackCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, "extraConfig:")
			assertContains(t, out, "cpuManagerPolicy: static")
			assertContains(t, out, "maxPods: 512")
		})
	}
}

// Contract: cozystack ships three IPv4 ARP-cache sysctls
// (gc_thresh1=4096, gc_thresh2=8192, gc_thresh3=16384). Required for
// dense pod / service deployments; default Talos values run out at
// ~1024 entries. Values are quoted strings (Talos sysctls API
// requires string-typed values).
func TestContract_Machine_Sysctls_GCThresh_Cozystack(t *testing.T) {
	for _, cell := range cozystackCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, "sysctls:")
			assertContains(t, out, `net.ipv4.neigh.default.gc_thresh1: "4096"`)
			assertContains(t, out, `net.ipv4.neigh.default.gc_thresh2: "8192"`)
			assertContains(t, out, `net.ipv4.neigh.default.gc_thresh3: "16384"`)
		})
	}
}

// Contract: cozystack does NOT emit vm.nr_hugepages by default
// (values.nr_hugepages: 0). The sysctl is opt-in: a future regression
// that always emitted vm.nr_hugepages: "0" would clobber any
// host-level hugepages tuning.
func TestContract_Machine_Sysctls_NrHugepages_AbsentByDefault_Cozystack(t *testing.T) {
	for _, cell := range cozystackCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertNotContains(t, out, "vm.nr_hugepages")
		})
	}
}

// Contract: when an operator sets nr_hugepages, cozystack emits the
// sysctl as a quoted string (Talos requires sysctl values typed as
// strings). The override path renders only when the value is truthy
// (non-zero), so 0 stays absent.
func TestContract_Machine_Sysctls_NrHugepages_PresentWhenSet_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"nr_hugepages":      1024,
		"advertisedSubnets": []any{testAdvertisedSubnet},
	})
	assertContains(t, out, `vm.nr_hugepages: "1024"`)
}

// Contract: cozystack pins seven kernel modules (openvswitch, drbd,
// drbd_transport_tcp, zfs, spl, vfio_pci, vfio_iommu_type1). Each is
// required by a specific cozystack feature: openvswitch for Cilium
// netkit-style routing, drbd for DRBD storage, zfs+spl for ZFS, vfio_*
// for PCI passthrough.
// drbd carries `parameters: [usermode_helper=disabled]` — required so
// drbd does not invoke /sbin/drbdadm at every state change (the
// cozystack image does not ship drbdadm). drbd_transport_tcp is listed
// explicitly because the Talos v1.14 kernel has an empty modprobe path,
// so DRBD's request_module() for its transport no longer loads it and
// every DRBD resource stays in Connecting. Removing any of these
// modules silently breaks the matching feature.
func TestContract_Machine_KernelModules_Cozystack(t *testing.T) {
	for _, cell := range cozystackCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, "kernel:")
			assertContains(t, out, "modules:")
			assertContains(t, out, "- name: openvswitch")
			assertContains(t, out, "- name: drbd")
			assertContains(t, out, "- usermode_helper=disabled")
			assertContains(t, out, "- name: drbd_transport_tcp")
			assertContains(t, out, "- name: zfs")
			assertContains(t, out, "- name: spl")
			assertContains(t, out, "- name: vfio_pci")
			assertContains(t, out, "- name: vfio_iommu_type1")
		})
	}
}

// === Cozystack extension points (extraKernelModules / extraSysctls / extraKubeletExtraArgs / extraMachineFiles) ===
//
// The cozystack preset ships hard-coded defaults for kernel modules,
// sysctls, kubelet extraConfig, and machine.files. Operators wanting
// to extend any of these without forking the preset set the matching
// `extra*` values key; the chart appends operator entries to the
// built-in set.
//
// The built-in set is load-bearing for cozystack's storage /
// networking / runtime stack and is NEVER overridable by an
// extension entry:
//
//   - List-shaped `extra*` values (extraKernelModules,
//     extraMachineFiles) append unconditionally; duplicates by
//     identifying field are tolerated at apply time by Talos
//     (modules dedupe on load; collision-by-path on machine.files
//     is the operator's responsibility).
//   - Map-shaped `extra*` values (extraKubeletExtraArgs, extraSysctls)
//     are guarded at template time by chart-level `fail`: any operator
//     key that names a built-in (e.g. extraSysctls.gc_thresh1) blocks
//     the render with a hint pointing at the offending key. yaml.v3
//     (used by Talos config decode and by the upgrade-time body
//     writeback in this same branch) rejects duplicate map keys on
//     decode, so a silent emit-both merge would produce a config that
//     cannot round-trip. The escape hatch is to fork the preset.
//
// The contract tests below pin both shapes: `_AppendValues` /
// `_MergeInto*` round-trip-decode the rendered output through yaml.v3
// (substring asserts on the bytes would silently pass for invalid
// duplicate-key output), and `_RejectsCollisionWithBuiltin` pins the
// failure mode for every built-in key.

// Contract: values.extraKernelModules APPENDS to the cozystack preset's
// built-in module list — it never overrides. The built-in seven
// (openvswitch, drbd, drbd_transport_tcp, zfs, spl, vfio_pci,
// vfio_iommu_type1) are load-bearing for cozystack's storage/networking
// stack, so an operator who supplies extra modules must NOT silently
// drop any of the built-ins.
func TestContract_Machine_ExtraKernelModules_Cozystack_AppendValues(t *testing.T) {
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"extraKernelModules": []any{
			map[string]any{"name": "nf_conntrack"},
			map[string]any{"name": "br_netfilter"},
		},
	})
	// Built-in seven still present.
	assertContains(t, out, "- name: openvswitch")
	assertContains(t, out, "- name: drbd")
	assertContains(t, out, "- usermode_helper=disabled")
	assertContains(t, out, "- name: drbd_transport_tcp")
	assertContains(t, out, "- name: zfs")
	assertContains(t, out, "- name: spl")
	assertContains(t, out, "- name: vfio_pci")
	assertContains(t, out, "- name: vfio_iommu_type1")
	// Operator-supplied modules appended.
	assertContains(t, out, "- name: nf_conntrack")
	assertContains(t, out, "- name: br_netfilter")
}

// Contract: an empty values.extraKernelModules (or its default `[]`)
// leaves the cozystack module list IDENTICAL to the built-in seven — no
// `[]` suffix, no empty-list artifact, no trailing module lines. The
// `{{- with .Values.extraKernelModules }}` guard relies on Helm's
// emptiness check; a regression that swaps `with` for a bare
// `toYaml .Values.extraKernelModules` would emit `[]` after
// vfio_iommu_type1 and either fail YAML parse or pin the wrong list
// shape. Boundary case between the unset path
// (TestContract_Machine_KernelModules_Cozystack) and the set path
// (_AppendValues).
func TestContract_Machine_ExtraKernelModules_Cozystack_EmptyOmitsAppend(t *testing.T) {
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets":  []any{testAdvertisedSubnet},
		"extraKernelModules": []any{},
	})
	// Built-in seven present.
	assertContains(t, out, "- name: vfio_iommu_type1")
	// No empty-list artifact after the built-in tail.
	assertNotContains(t, out, "vfio_iommu_type1\n    []")
	assertNotContains(t, out, "vfio_iommu_type1\n[]")
	// Exactly seven `- name:` lines inside the modules block: parse the
	// block bounds and count. Anchors `kernel:` / `certSANs:` are the
	// adjacent siblings under machine.* in the cozystack chart.
	kernelIdx := strings.Index(out, "  kernel:")
	if kernelIdx < 0 {
		t.Fatalf("kernel: block missing from rendered output")
	}
	tail := out[kernelIdx:]
	endIdx := strings.Index(tail, "  certSANs:")
	if endIdx < 0 {
		t.Fatalf("certSANs: sibling missing — block bounds undetectable")
	}
	block := tail[:endIdx]
	gotCount := strings.Count(block, "- name:")
	if gotCount != 7 {
		t.Errorf("expected 7 modules in kernel.modules block with empty extraKernelModules, got %d\nblock:\n%s", gotCount, block)
	}
}

// Contract: values.extraKernelModules entries pass through verbatim,
// including the `parameters:` list. A module that needs a module-param
// (the way the built-in drbd carries `usermode_helper=disabled`) must
// emit it identically when supplied through values, otherwise the
// values-driven path silently differs from the hard-coded one.
func TestContract_Machine_ExtraKernelModules_Cozystack_PreservesParameters(t *testing.T) {
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"extraKernelModules": []any{
			map[string]any{
				"name":       "nf_conntrack",
				"parameters": []any{"hashsize=131072"},
			},
		},
	})
	assertContains(t, out, "- name: nf_conntrack")
	assertContains(t, out, "- hashsize=131072")
}

// Contract: values.extraKubeletExtraArgs entries merge into the
// kubelet.extraConfig map alongside the cozystack preset's
// `cpuManagerPolicy: static` and `maxPods: 512`. The merge is
// validated by round-trip through yaml.v3 — Talos's config decoder
// uses yaml.v3 which REJECTS duplicate map keys, so the rendered
// output must contain each key exactly once. Operator keys must be
// disjoint from the built-in set (the collision case is rejected at
// render time — see _RejectsCollisionWithBuiltin).
func TestContract_Machine_ExtraKubeletExtraArgs_Cozystack_MergeIntoExtraConfig(t *testing.T) {
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"extraKubeletExtraArgs": map[string]any{
			"feature-gates": "NodeSwap=true",
		},
	})
	extraConfig := decodeKubeletExtraConfig(t, out)
	if got, want := extraConfig["cpuManagerPolicy"], "static"; got != want {
		t.Errorf("cpuManagerPolicy: got %v, want %v", got, want)
	}
	// yaml.v3 decodes the bare numeric 512 as int; the test pins the
	// numeric type as well as the value so a regression that quoted
	// the built-in would also surface.
	if got, want := extraConfig["maxPods"], 512; got != want {
		t.Errorf("maxPods: got %v (%T), want %v (int)", got, got, want)
	}
	if got, want := extraConfig["feature-gates"], "NodeSwap=true"; got != want {
		t.Errorf("feature-gates: got %v, want %v", got, want)
	}
}

// Contract: an operator key in extraKubeletExtraArgs that collides
// with a built-in extraConfig key (cpuManagerPolicy, maxPods) MUST
// fail at render time with a precise hint. yaml.v3 rejects duplicate
// map keys on decode, so a silent merge would produce a Talos config
// that cannot round-trip. Fork-the-preset is the documented escape
// hatch; this test pins the rejection so the fork path is the only
// way an operator can change a built-in default.
func TestContract_Machine_ExtraKubeletExtraArgs_Cozystack_RejectsCollisionWithBuiltin(t *testing.T) {
	cases := []string{"cpuManagerPolicy", "maxPods"}
	for _, key := range cases {
		t.Run(key, func(t *testing.T) {
			err := renderCozystackExpectError(t, helmEngineEmptyLookup, map[string]any{
				"advertisedSubnets": []any{testAdvertisedSubnet},
				"extraKubeletExtraArgs": map[string]any{
					key: "operator-value",
				},
			})
			if err == nil {
				t.Fatalf("expected render error for collision on key %q, got nil", key)
			}
			msg := err.Error()
			if !strings.Contains(msg, key) {
				t.Errorf("error message must name the offending key %q; got: %v", key, err)
			}
			if !strings.Contains(msg, "extraKubeletExtraArgs") {
				t.Errorf("error message must name the offending values key extraKubeletExtraArgs; got: %v", err)
			}
		})
	}
}

// Contract: values.extraSysctls entries merge into machine.sysctls
// alongside the cozystack preset's gc_thresh* + vm.nr_hugepages
// defaults. Round-trip-decoded through yaml.v3 so a regression that
// emits a duplicate key would fail decode here.
func TestContract_Machine_ExtraSysctls_Cozystack_MergeIntoSysctls(t *testing.T) {
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"extraSysctls": map[string]any{
			"net.core.somaxconn": "65535",
		},
	})
	sysctls := decodeMachineSysctls(t, out)
	// Talos requires sysctl values be strings; the chart's hardcoded
	// gc_thresh* entries are explicitly quoted to match. Pin both the
	// value and the string type so a regression that emits unquoted
	// integers would surface.
	for _, k := range []string{
		"net.ipv4.neigh.default.gc_thresh1",
		"net.ipv4.neigh.default.gc_thresh2",
		"net.ipv4.neigh.default.gc_thresh3",
	} {
		v, ok := sysctls[k].(string)
		if !ok {
			t.Errorf("sysctl %q: expected string, got %T (value %v)", k, sysctls[k], sysctls[k])
		}
		if v == "" {
			t.Errorf("sysctl %q: expected non-empty string value, got empty", k)
		}
	}
	if got, want := sysctls["net.core.somaxconn"], "65535"; got != want {
		t.Errorf("operator sysctl: got %v, want %v", got, want)
	}
}

// Contract: an operator key in extraSysctls that collides with the
// preset's built-in machine.sysctls keys MUST fail render. Same
// rationale as extraKubeletExtraArgs.
func TestContract_Machine_ExtraSysctls_Cozystack_RejectsCollisionWithBuiltin(t *testing.T) {
	cases := []string{
		"vm.nr_hugepages",
		"net.ipv4.neigh.default.gc_thresh1",
		"net.ipv4.neigh.default.gc_thresh2",
		"net.ipv4.neigh.default.gc_thresh3",
		"net.ipv4.tcp_orphan_retries",
		"net.ipv4.tcp_fin_timeout",
		"net.core.netdev_max_backlog",
		"net.core.netdev_budget",
		"net.core.netdev_budget_usecs",
	}
	for _, key := range cases {
		t.Run(key, func(t *testing.T) {
			err := renderCozystackExpectError(t, helmEngineEmptyLookup, map[string]any{
				"advertisedSubnets": []any{testAdvertisedSubnet},
				"extraSysctls": map[string]any{
					key: "operator-value",
				},
			})
			if err == nil {
				t.Fatalf("expected render error for collision on key %q, got nil", key)
			}
			msg := err.Error()
			if !strings.Contains(msg, key) {
				t.Errorf("error message must name the offending key %q; got: %v", key, err)
			}
			if !strings.Contains(msg, "extraSysctls") {
				t.Errorf("error message must name the offending values key extraSysctls; got: %v", err)
			}
		})
	}
}

// Contract: cozystack ships five always-on DRBD/LINSTOR network sysctls.
// These resolve TCP-port exhaustion observed on production clusters
// under DRBD reconnect storms: tcp_orphan_retries/tcp_fin_timeout speed
// reclamation of orphaned and FIN-WAIT sockets, netdev_* widen the
// receive backlog. All values are quoted strings (Talos sysctls API
// requires string-typed values). Unlike the tcp_keepalive_* triplet,
// these carry no node-wide blast radius and are not gated.
func TestContract_Machine_Sysctls_DRBDTuning_Cozystack(t *testing.T) {
	for _, cell := range cozystackCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, `net.ipv4.tcp_orphan_retries: "3"`)
			assertContains(t, out, `net.ipv4.tcp_fin_timeout: "30"`)
			assertContains(t, out, `net.core.netdev_max_backlog: "5000"`)
			assertContains(t, out, `net.core.netdev_budget: "600"`)
			assertContains(t, out, `net.core.netdev_budget_usecs: "8000"`)
		})
	}
}

// Contract: the tcp_keepalive_* triplet is opt-in and absent by default
// (values.tcpKeepaliveTuning: false). These sysctls are kernel-wide —
// they change failure detection for every idle TCP socket on the node,
// not just DRBD — so a regression that always emitted them would
// silently shorten idle timeouts cluster-wide.
func TestContract_Machine_Sysctls_TCPKeepalive_AbsentByDefault_Cozystack(t *testing.T) {
	for _, cell := range cozystackCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertNotContains(t, out, "tcp_keepalive")
		})
	}
}

// Contract: when an operator opts in via tcpKeepaliveTuning, cozystack
// emits the three keepalive sysctls as quoted strings.
func TestContract_Machine_Sysctls_TCPKeepalive_PresentWhenEnabled_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets":  []any{testAdvertisedSubnet},
		"tcpKeepaliveTuning": true,
	})
	assertContains(t, out, `net.ipv4.tcp_keepalive_time: "600"`)
	assertContains(t, out, `net.ipv4.tcp_keepalive_intvl: "10"`)
	assertContains(t, out, `net.ipv4.tcp_keepalive_probes: "6"`)
}

// Contract: while tcpKeepaliveTuning is off (the default) the keepalive
// keys are NOT preset-owned, so an operator may supply them via
// extraSysctls without tripping the collision guard. The operator value
// renders as the sole keepalive entry.
func TestContract_Machine_Sysctls_TCPKeepalive_OperatorSettableWhenDisabled_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"extraSysctls": map[string]any{
			"net.ipv4.tcp_keepalive_time": "1200",
		},
	})
	sysctls := decodeMachineSysctls(t, out)
	if got, want := sysctls["net.ipv4.tcp_keepalive_time"], "1200"; got != want {
		t.Errorf("operator keepalive sysctl: got %v, want %v", got, want)
	}
}

// Contract: once tcpKeepaliveTuning is on, the keepalive keys become
// preset-owned and an extraSysctls collision on them MUST fail render —
// otherwise yaml.v3 would reject the duplicate map key on decode.
func TestContract_Machine_Sysctls_TCPKeepalive_RejectsCollisionWhenEnabled_Cozystack(t *testing.T) {
	for _, key := range []string{
		"net.ipv4.tcp_keepalive_time",
		"net.ipv4.tcp_keepalive_intvl",
		"net.ipv4.tcp_keepalive_probes",
	} {
		t.Run(key, func(t *testing.T) {
			err := renderCozystackExpectError(t, helmEngineEmptyLookup, map[string]any{
				"advertisedSubnets":  []any{testAdvertisedSubnet},
				"tcpKeepaliveTuning": true,
				"extraSysctls": map[string]any{
					key: "operator-value",
				},
			})
			if err == nil {
				t.Fatalf("expected render error for collision on key %q, got nil", key)
			}
			if msg := err.Error(); !strings.Contains(msg, key) || !strings.Contains(msg, "extraSysctls") {
				t.Errorf("error must name key %q and extraSysctls; got: %v", key, err)
			}
		})
	}
}

// Contract: the generic preset carries none of cozystack's DRBD sysctl
// opinions. A regression that leaked the cozystack tuning into the
// generic helper would surface here.
func TestContract_Machine_Sysctls_DRBDTuning_AbsentOnGeneric(t *testing.T) {
	for _, cell := range genericCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertNotContains(t, out, "tcp_orphan_retries")
			assertNotContains(t, out, "tcp_fin_timeout")
			assertNotContains(t, out, "netdev_max_backlog")
			assertNotContains(t, out, "tcp_keepalive")
		})
	}
}

// decodeKubeletExtraConfig parses every YAML document in the rendered
// output and returns the machine.kubelet.extraConfig map from
// whichever document carries it. Uses yaml.v3 directly (the decoder
// Talos uses internally) so a duplicate map key in the rendered
// output fails decoding here — the test surfaces the defect instead
// of asserting on substring presence over invalid YAML.
func decodeKubeletExtraConfig(t *testing.T, out string) map[string]any {
	t.Helper()
	return decodeMachineSubMap(t, out, "kubelet", "extraConfig")
}

func decodeMachineSysctls(t *testing.T, out string) map[string]any {
	t.Helper()
	return decodeMachineSubMap(t, out, "sysctls")
}

func decodeMachineSubMap(t *testing.T, out string, path ...string) map[string]any {
	t.Helper()

	dec := yaml.NewDecoder(strings.NewReader(out))
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if err != nil {
			if err.Error() == "EOF" {
				break
			}
			t.Fatalf("decoding rendered YAML: %v", err)
		}
		machine, ok := doc["machine"].(map[string]any)
		if !ok {
			continue
		}
		cur := any(machine)
		for _, p := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				cur = nil
				break
			}
			cur = m[p]
		}
		if m, ok := cur.(map[string]any); ok {
			return m
		}
	}
	t.Fatalf("no document carried machine.%s in rendered output:\n%s", strings.Join(path, "."), out)
	return nil
}

// Contract: values.extraMachineFiles entries append to machine.files
// alongside the cozystack preset's CRI-customization and lvm.conf
// entries. The built-in two must stay intact.
func TestContract_Machine_ExtraMachineFiles_Cozystack_AppendsToFiles(t *testing.T) {
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"extraMachineFiles": []any{
			map[string]any{
				"path":    "/etc/example/operator.conf",
				"op":      "create",
				"content": "hello=world\n",
			},
		},
	})
	// Built-in files preserved.
	assertContains(t, out, "path: /etc/cri/conf.d/20-customization.part")
	assertContains(t, out, "path: /etc/lvm/lvm.conf")
	// Operator-supplied entry appended.
	assertContains(t, out, "path: /etc/example/operator.conf")
	assertContains(t, out, "hello=world")
}

// === Generic extension points: emit-only-when-set ===
//
// The generic preset ships no defaults for any of these blocks. Each
// rendered block appears ONLY when the matching values key is
// non-empty. Pinning the on-state here so a regression that always
// emits an empty `modules: []` (etc.) would fail; the off-state stays
// pinned by TestContract_Machine_NoCozystackOpinionsOnGeneric.

// Contract: generic preset emits machine.kernel.modules ONLY when
// values.extraKernelModules is non-empty.
func TestContract_Machine_ExtraKernelModules_Generic_NonEmptyEmitsBlock(t *testing.T) {
	out := renderGenericWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"extraKernelModules": []any{
			map[string]any{"name": "nf_conntrack"},
		},
	})
	assertContains(t, out, "kernel:")
	assertContains(t, out, "modules:")
	assertContains(t, out, "- name: nf_conntrack")
}

// Contract: generic preset emits kubelet.extraConfig ONLY when
// values.extraKubeletExtraArgs is non-empty (default is `{}`, so the
// preset renders kubelet with only nodeIP.validSubnets).
func TestContract_Machine_ExtraKubeletExtraArgs_Generic_NonEmptyEmitsBlock(t *testing.T) {
	out := renderGenericWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"extraKubeletExtraArgs": map[string]any{
			"feature-gates": "NodeSwap=true",
		},
	})
	assertContains(t, out, "extraConfig:")
	assertContains(t, out, "feature-gates: NodeSwap=true")
}

// Contract: generic preset emits machine.sysctls ONLY when
// values.extraSysctls is non-empty.
func TestContract_Machine_ExtraSysctls_Generic_NonEmptyEmitsBlock(t *testing.T) {
	out := renderGenericWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"extraSysctls": map[string]any{
			"net.core.somaxconn": "65535",
		},
	})
	assertContains(t, out, "sysctls:")
	assertContains(t, out, "net.core.somaxconn:")
	assertContains(t, out, `"65535"`)
}

// Contract: generic preset emits machine.files ONLY when
// values.extraMachineFiles is non-empty.
func TestContract_Machine_ExtraMachineFiles_Generic_NonEmptyEmitsBlock(t *testing.T) {
	out := renderGenericWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"extraMachineFiles": []any{
			map[string]any{
				"path":    "/etc/example/operator.conf",
				"op":      "create",
				"content": "hello=world\n",
			},
		},
	})
	assertContains(t, out, "files:")
	assertContains(t, out, "path: /etc/example/operator.conf")
}

// Contract: cozystack always prepends 127.0.0.1 to machine.certSANs
// (separate from the controlplane-only cluster.apiServer.certSANs
// pinned in contract_cluster_test.go). machine-level certSANs control
// the talosd API certificate; without 127.0.0.1, local talosctl
// against the node fails TLS validation on loopback. Both controlplane
// and worker templates emit it.
func TestContract_Machine_CertSANs_LoopbackUnconditional_Cozystack(t *testing.T) {
	for _, cell := range cozystackCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			// machine.certSANs is at indent 2 ("  certSANs:"). The cluster.apiServer
			// variant is at indent 4 — the same substring matches both,
			// but cozystack workers have no cluster.apiServer at all, so
			// passing on workers proves machine.certSANs is present.
			assertContains(t, out, "certSANs:")
			assertContains(t, out, "- 127.0.0.1")
		})
	}
}

// Contract: cozystack emits two `machine.files[]` entries:
//  1. /etc/cri/conf.d/20-customization.part — sets
//     device_ownership_from_security_context = true on both legacy
//     (io.containerd.grpc.v1.cri) and v2 (io.containerd.cri.v1.runtime)
//     plugin paths. Required for SR-IOV / GPU device plugins to
//     surface inside privileged containers. It also enables NRI,
//     which Talos ships disabled: the nri-volume-qos plugin applies
//     per-volume IO limits through it, and fails without the socket.
//  2. /etc/lvm/lvm.conf — disables LVM backup/archive and sets a
//     global_filter that excludes drbd, dm-, zd-, loop devices.
//     Required so LVM does not race the storage stack at boot, and
//     so the host never activates a volume group living inside a
//     loop-mounted image.
//
// Both files use op: create / op: overwrite respectively. A regression
// removing either silently breaks GPU/SRIOV or LVM ordering.
func TestContract_Machine_Files_Cozystack(t *testing.T) {
	for _, cell := range cozystackCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, "files:")
			assertContains(t, out, "path: /etc/cri/conf.d/20-customization.part")
			assertContains(t, out, "op: create")
			assertContains(t, out, "device_ownership_from_security_context = true")
			assertContains(t, out, `[plugins."io.containerd.grpc.v1.cri"]`)
			assertContains(t, out, `[plugins."io.containerd.cri.v1.runtime"]`)
			assertContains(t, out, "[plugins.\"io.containerd.nri.v1.nri\"]\n          disable = false")
			assertContains(t, out, "path: /etc/lvm/lvm.conf")
			assertContains(t, out, "op: overwrite")
			assertContains(t, out, "permissions: 0o644")
			assertContains(t, out, `r|^/dev/drbd.*|`)
			assertContains(t, out, `r|^/dev/dm-.*|`)
			assertContains(t, out, `r|^/dev/zd.*|`)
			assertContains(t, out, `r|^/dev/loop.*|`)
		})
	}
}

// Contract: cozystack ships a default install.image pointing at the
// cozystack-built Talos image. Operators can override via values.image
// (or the `talm init --image` flag, see init.go). The default tag is
// versioned (`v1.12.6` at the time of writing) — the test pins only
// the registry/repo prefix so a routine version bump does not require
// updating this test.
func TestContract_Machine_Install_Image_DefaultsToCozystackBuild(t *testing.T) {
	for _, cell := range cozystackCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, "image: ghcr.io/cozystack/cozystack/talos:")
		})
	}
}

// Contract: when an operator sets values.image, cozystack emits the
// override verbatim (no leading whitespace munging, no quoting).
// Pins the substitution path so a future regression that adds quoting
// or trimming would surface here.
func TestContract_Machine_Install_Image_Override_Cozystack(t *testing.T) {
	const customImage = "registry.example.com/talos:custom-build"
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"image":             customImage,
		"advertisedSubnets": []any{testAdvertisedSubnet},
	})
	assertContains(t, out, "image: "+customImage)
}

// === generic-only contracts: pin minimalism ===

// Contract: generic chart does NOT emit cozystack-specific machine
// fields. extraConfig (cpuManagerPolicy, maxPods), sysctls, kernel
// modules, machine.certSANs (no unconditional 127.0.0.1), files,
// install.image — none of these appear when generic is rendered with
// its default values.yaml. Pinning the absence prevents accidental
// "I copied from cozystack" drift.
func TestContract_Machine_NoCozystackOpinionsOnGeneric(t *testing.T) {
	for _, cell := range genericCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			// kubelet block is present but lacks extraConfig.
			assertNotContains(t, out, "extraConfig:")
			assertNotContains(t, out, "cpuManagerPolicy")
			assertNotContains(t, out, "maxPods")
			// No sysctls block.
			assertNotContains(t, out, "sysctls:")
			assertNotContains(t, out, "gc_thresh")
			// No kernel modules block.
			assertNotContains(t, out, "kernel:")
			assertNotContains(t, out, "openvswitch")
			assertNotContains(t, out, "drbd")
			// No machine-level files block.
			assertNotContains(t, out, "containerd")
			assertNotContains(t, out, "lvm.conf")
			// No install.image (generic ships no default image).
			assertNotContains(t, out, "image:")
		})
	}
}

// Contract: generic chart's machine.certSANs section appears only
// when an operator supplies values.certSANs. With the default empty
// list, the section is fully omitted (no `certSANs:` key on
// machine-level at all). This is a deliberate deviation from cozystack
// — the test pins the omission.
func TestContract_Machine_GenericCertSANs_AbsentByDefault(t *testing.T) {
	for _, cell := range genericCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			// On worker generic emits no apiServer either, so the entire
			// "certSANs:" substring should be absent.
			if cell.templateFile == workerTpl {
				assertNotContains(t, out, "certSANs:")
			}
			// On controlplane the cluster.apiServer block uses `with` so
			// certSANs is also absent. The default-render output should
			// not contain the unconditional loopback either.
			assertNotContains(t, out, "- 127.0.0.1")
		})
	}
}

// Contract: when generic operator supplies machine-level certSANs via
// values.certSANs, the chart emits them on BOTH machine.certSANs and
// cluster.apiServer.certSANs (controlplane only) with no extra entries.
func TestContract_Machine_GenericCertSANs_AppendsBothLevels(t *testing.T) {
	out := renderGenericWith(t, helmEngineEmptyLookup, map[string]any{
		"certSANs":          []any{"san.example.com"},
		"advertisedSubnets": []any{testAdvertisedSubnet},
	})
	assertContains(t, out, "- san.example.com")
	assertNotContains(t, out, "- 127.0.0.1")
}

// Contract: cozystack chart includes a registries.mirrors block for
// docker.io pointing at https://mirror.gcr.io. This is emitted only
// in the legacy schema (multi-doc Talos uses RegistryMirrorConfig as
// a separate document, pinned in contract_network_test.go).
func TestContract_Machine_Registries_DockerMirror_LegacyCozystack(t *testing.T) {
	cases := []chartCell{
		{"cozystack/legacy/controlplane", cozystackChartPath, controlplaneTpl, ""},
		{"cozystack/legacy/worker", cozystackChartPath, workerTpl, ""},
	}
	for _, cell := range cases {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, "registries:")
			assertContains(t, out, "mirrors:")
			assertContains(t, out, "docker.io:")
			assertContains(t, out, "- https://mirror.gcr.io")
		})
	}
}

// Contract: generic chart emits no registries block at all (no Docker
// mirror hardcoded). Operators must declare their own registry
// configuration via per-node body overlays.
func TestContract_Machine_NoRegistriesOnGeneric(t *testing.T) {
	for _, cell := range genericCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertNotContains(t, out, "registries:")
			assertNotContains(t, out, "mirror.gcr.io")
		})
	}
}

// Contract: timeServers values render machine.time.servers on
// both charts, letting a node on an isolated network point at a local
// NTP source without hand-editing the generated config.
func TestContract_Machine_TimeServers_RenderWhenSet(t *testing.T) {
	t.Run("cozystack", func(t *testing.T) {
		out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"timeServers":       []any{"192.0.2.1", "192.0.2.2"},
		})
		assertContains(t, out, "time:")
		assertContains(t, out, "servers:")
		assertContains(t, out, "- 192.0.2.1")
		assertContains(t, out, "- 192.0.2.2")
	})
	t.Run("generic", func(t *testing.T) {
		out := renderGenericWith(t, simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"timeServers":       []any{"192.0.2.1"},
		})
		assertContains(t, out, "time:")
		assertContains(t, out, "- 192.0.2.1")
	})
}

// Contract: no machine.time block when timeServers is unset (the
// default). The "\n  time:" anchor is the 2-space-indented machine.time
// key, so it does not collide with the tcp_keepalive_time sysctl.
func TestContract_Machine_TimeServers_EmptyByDefault(t *testing.T) {
	t.Run("cozystack", func(t *testing.T) {
		out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
		})
		assertNotContains(t, out, "\n  time:")
	})
	t.Run("generic", func(t *testing.T) {
		out := renderGenericWith(t, simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
		})
		assertNotContains(t, out, "\n  time:")
	})
}

// Contract: registryMirrors drives both the legacy
// registries.mirrors block and the multidoc RegistryMirrorConfig
// documents. The docker.io → mirror.gcr.io default is preserved and
// additional mirrors (e.g. ghcr.io) are added, so an operator mirroring
// more registries no longer has to fork the preset.
func TestContract_Machine_RegistryMirrors_CustomMirror_Cozystack(t *testing.T) {
	mirrors := map[string]any{
		"docker.io": map[string]any{"endpoints": []any{"https://mirror.gcr.io"}},
		"ghcr.io":   map[string]any{"endpoints": []any{"https://registry.example.com/v2/ghcr.io"}},
	}

	t.Run("multidoc", func(t *testing.T) {
		out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"registryMirrors":   mirrors,
		})
		assertContains(t, out, "kind: RegistryMirrorConfig")
		assertContains(t, out, "name: ghcr.io")
		assertContains(t, out, "https://registry.example.com/v2/ghcr.io")
		assertContains(t, out, "name: docker.io")
	})

	t.Run("legacy", func(t *testing.T) {
		out := renderLegacyChart(t, cozystackChartPath, "cozystack/templates/controlplane.yaml", simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"registryMirrors":   mirrors,
		})
		assertContains(t, out, "ghcr.io:")
		assertContains(t, out, "- https://registry.example.com/v2/ghcr.io")
		assertContains(t, out, "docker.io:")
	})
}

// Contract: the working opt-out is nulling the key
// (registryMirrors: nil), which emits no registry config on cozystack —
// neither the legacy registries block nor a RegistryMirrorConfig. This is
// faithful to production: the engine deep-merges per-node overrides, and a
// nil override stays nil (whereas {} would merge-fill the default
// docker.io mirror back in, so {} is NOT an opt-out).
func TestContract_Machine_RegistryMirrors_NullClears_Cozystack(t *testing.T) {
	t.Run("multidoc", func(t *testing.T) {
		out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"registryMirrors":   nil,
		})
		assertNotContains(t, out, "kind: RegistryMirrorConfig")
	})

	t.Run("legacy", func(t *testing.T) {
		out := renderLegacyChart(t, cozystackChartPath, "cozystack/templates/controlplane.yaml", simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"registryMirrors":   nil,
		})
		assertNotContains(t, out, "registries:")
	})
}

// Contract: a registryMirrors entry with no endpoints fails fast
// rather than emitting endpoints: null, matching the bond / vlan guards.
func TestContract_Machine_RegistryMirrors_NoEndpoints_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors":   map[string]any{"ghcr.io": map[string]any{}},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a registryMirrors entry with no endpoints")
	}
	if !strings.Contains(err.Error(), "endpoints") {
		t.Errorf("error should explain the missing endpoints, got %v", err)
	}
}

// Contract: a nil-valued registryMirrors key (`ghcr.io:` with
// nothing after it in YAML) fails fast with a precise message instead of
// panicking with an opaque "nil pointer evaluating interface {}.endpoints"
// Go-template error.
func TestContract_Machine_RegistryMirrors_NilValue_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors":   map[string]any{"ghcr.io": nil},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a nil-valued registryMirrors key")
	}
	if strings.Contains(err.Error(), "nil pointer evaluating") {
		t.Errorf("error should be the friendly mapping message, not the opaque nil-pointer panic, got %v", err)
	}
	if !strings.Contains(err.Error(), "must be a mapping") {
		t.Errorf("error should explain the value must be a mapping, got %v", err)
	}
}

// Contract: registryTLS pins TLS behaviour per registry endpoint host. On
// the multi-doc schema each host becomes its own RegistryTLSConfig
// document. The key is the endpoint host, not the mirror name, so a
// self-signed pull-through mirror can be trusted without touching the
// mirror list.
func TestContract_Machine_RegistryTLS_Multidoc_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS": map[string]any{
			"mirror.example.invalid": map[string]any{"insecureSkipVerify": true},
		},
	})
	assertContains(t, out, "kind: RegistryTLSConfig")
	assertContains(t, out, "name: mirror.example.invalid")
	assertContains(t, out, "insecureSkipVerify: true")
}

// Contract: on the legacy schema the same knob lands in
// machine.registries.config.<host>.tls, which is where pre-1.12 Talos
// reads it from.
func TestContract_Machine_RegistryTLS_Legacy_Cozystack(t *testing.T) {
	out := renderLegacyChart(t, cozystackChartPath, "cozystack/templates/controlplane.yaml", simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS": map[string]any{
			"mirror.example.invalid": map[string]any{"insecureSkipVerify": true},
		},
	})
	assertContains(t, out, "config:")
	assertContains(t, out, "mirror.example.invalid:")
	assertContains(t, out, "tls:")
	assertContains(t, out, "insecureSkipVerify: true")
}

// Contract: a registryTLS entry must state insecureSkipVerify explicitly.
// Silently defaulting it would decide a security posture for the operator.
func TestContract_Machine_RegistryTLS_MissingFlag_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS":       map[string]any{"mirror.example.invalid": map[string]any{}},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a registryTLS entry with no insecureSkipVerify")
	}
	if !strings.Contains(err.Error(), "insecureSkipVerify") {
		t.Errorf("error should name the missing key, got %v", err)
	}
}

// Contract: a nil-valued registryTLS key fails with the mapping message
// rather than an opaque nil-pointer template panic.
func TestContract_Machine_RegistryTLS_NilValue_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS":       map[string]any{"mirror.example.invalid": nil},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a nil-valued registryTLS key")
	}
	if strings.Contains(err.Error(), "nil pointer evaluating") {
		t.Errorf("error should be the friendly mapping message, not a nil-pointer panic, got %v", err)
	}
	if !strings.Contains(err.Error(), "must be a mapping") {
		t.Errorf("error should explain the value must be a mapping, got %v", err)
	}
}

// Contract: insecureSkipVerify false is emitted verbatim — the knob can
// pin verification ON, not only off.
func TestContract_Machine_RegistryTLS_FalseIsEmitted_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS": map[string]any{
			"mirror.example.invalid": map[string]any{"insecureSkipVerify": false},
		},
	})
	assertContains(t, out, "kind: RegistryTLSConfig")
	assertContains(t, out, "insecureSkipVerify: false")
}

// testRegistryCAPEM is a syntactically-shaped PEM block; the render never
// parses it (Talos validates on load), so a placeholder body is enough.
const testRegistryCAPEM = "-----BEGIN CERTIFICATE-----\nMIIBplaceholder\n-----END CERTIFICATE-----"

// Contract: registryTLS.ca is supplied as PEM — the form an operator has
// on disk — and the chart adapts it per schema. The multi-doc
// RegistryTLSConfig takes PEM verbatim.
func TestContract_Machine_RegistryTLS_CA_Multidoc_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS": map[string]any{
			"mirror.example.invalid": map[string]any{"ca": testRegistryCAPEM},
		},
	})
	assertContains(t, out, "kind: RegistryTLSConfig")
	assertContains(t, out, "ca: |-")
	assertContains(t, out, "-----BEGIN CERTIFICATE-----")
	assertContains(t, out, "-----END CERTIFICATE-----")
}

// Contract: the legacy machine.registries.config.<host>.tls.ca field is
// Base64Bytes — it base64-decodes on load — so the same PEM must be
// emitted base64-encoded there, not verbatim.
func TestContract_Machine_RegistryTLS_CA_Legacy_Cozystack(t *testing.T) {
	out := renderLegacyChart(t, cozystackChartPath, "cozystack/templates/controlplane.yaml", simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS": map[string]any{
			"mirror.example.invalid": map[string]any{"ca": testRegistryCAPEM},
		},
	})
	assertContains(t, out, "ca: "+base64.StdEncoding.EncodeToString([]byte(testRegistryCAPEM)))
	// The raw PEM must not leak into the legacy field, or Talos fails to decode it.
	assertNotContains(t, out, "-----BEGIN CERTIFICATE-----")
}

// Contract: supplying a ca alone is a complete, secure entry — it does not
// additionally require insecureSkipVerify to be spelled out.
func TestContract_Machine_RegistryTLS_CAOnly_NoFlagNeeded_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS": map[string]any{
			"mirror.example.invalid": map[string]any{"ca": testRegistryCAPEM},
		},
	})
	assertContains(t, out, "kind: RegistryTLSConfig")
	assertNotContains(t, out, "insecureSkipVerify")
}

// Contract: a scalar endpoints value (the missing-dash typo) fails with a
// precise message rather than a raw "range can't iterate" template error.
func TestContract_Machine_RegistryMirrors_ScalarEndpoints_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"ghcr.io": map[string]any{"endpoints": "https://mirror.example.invalid"},
		},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a scalar registryMirrors endpoints value")
	}
	if strings.Contains(err.Error(), "range can't iterate") {
		t.Errorf("error should be the friendly list message, not a raw template error, got %v", err)
	}
	if !strings.Contains(err.Error(), "endpoints") {
		t.Errorf("error should name the offending key, got %v", err)
	}
}

// Contract: a non-string ca fails with a precise message rather than a raw
// "wrong type for value" template error from trim.
func TestContract_Machine_RegistryTLS_NonStringCA_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS":       map[string]any{"mirror.example.invalid": map[string]any{"ca": 42}},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a non-string registryTLS ca")
	}
	if strings.Contains(err.Error(), "wrong type for value") {
		t.Errorf("error should be the friendly message, not a raw template error, got %v", err)
	}
	if !strings.Contains(err.Error(), "PEM") {
		t.Errorf("error should explain the expected PEM form, got %v", err)
	}
}

// Contract: registry knobs work on generic too. The generic preset ships
// no opinionated default, but a values file must stay portable between
// presets rather than silently losing its registry configuration.
func TestContract_Machine_RegistryMirrors_Generic(t *testing.T) {
	out := renderGenericWith(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"ghcr.io": map[string]any{"endpoints": []any{"https://mirror.example.invalid"}},
		},
		"registryTLS": map[string]any{
			"mirror.example.invalid": map[string]any{"insecureSkipVerify": true},
		},
	})
	assertContains(t, out, "kind: RegistryMirrorConfig")
	assertContains(t, out, "name: ghcr.io")
	assertContains(t, out, "kind: RegistryTLSConfig")
}

// Contract: an endpoint URL without a scheme is rejected by Talos
// ("unsupported scheme"), so it fails at render.
func TestContract_Machine_RegistryMirrors_SchemelessEndpoint_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"ghcr.io": map[string]any{"endpoints": []any{"mirror.example.invalid"}},
		},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a schemeless mirror endpoint")
	}
	if !strings.Contains(err.Error(), "scheme") {
		t.Errorf("error should explain the missing scheme, got %v", err)
	}
}

// Contract: insecureSkipVerify decides a security posture, so a non-bool
// (e.g. the YAML-ambiguous "off") is refused rather than emitted verbatim.
func TestContract_Machine_RegistryTLS_NonBoolFlag_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS": map[string]any{
			"mirror.example.invalid": map[string]any{"insecureSkipVerify": "off"},
		},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a non-bool insecureSkipVerify")
	}
	if !strings.Contains(err.Error(), "insecureSkipVerify") {
		t.Errorf("error should name the offending key, got %v", err)
	}
}

// Contract: Talos documents "*" as a first-class fallback mirror name. It
// is also a YAML alias indicator, so it must be emitted quoted or the
// rendered config no longer parses. Pinned by decoding, not by substring.
func TestContract_Machine_RegistryMirrors_FallbackKey_Multidoc_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"*": map[string]any{"endpoints": []any{"https://cache.example.invalid"}},
		},
	})
	for _, doc := range strings.Split(out, "\n---\n") {
		var v any
		if err := yaml.Unmarshal([]byte(doc), &v); err != nil {
			t.Fatalf("rendered document must be valid YAML, got %v in:\n%s", err, doc)
		}
	}
	assertContains(t, out, "kind: RegistryMirrorConfig")
}

func TestContract_Machine_RegistryMirrors_FallbackKey_Legacy_Cozystack(t *testing.T) {
	out := renderLegacyChart(t, cozystackChartPath, "cozystack/templates/controlplane.yaml", simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"*": map[string]any{"endpoints": []any{"https://cache.example.invalid"}},
		},
	})
	var v any
	if err := yaml.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("legacy render with a fallback mirror must be valid YAML, got %v", err)
	}
}

// harborStyleMirror returns the pull-through-cache shape that needs
// overridePath: the endpoint URL already carries /v2 and the registry
// name in its path, so containerd must not append /v2 again. Two
// endpoints on purpose: a regression that stamps the per-mirror
// overridePath onto the first endpoint only must fail the contract
// tests, so the fixture always carries a second endpoint to omit.
func harborStyleMirror() map[string]any {
	return map[string]any{
		"docker.io": map[string]any{
			"endpoints": []any{
				"https://mirror.example.com/v2/proxy-docker.io",
				"https://mirror2.example.com/v2/proxy-docker.io",
			},
			"overridePath": true,
			"skipFallback": true,
		},
	}
}

// machineDoc splits a rendered patch stream into documents and returns
// the one carrying the legacy machine: section. yaml.Unmarshal alone
// would read only the first document, silently ignoring a render whose
// machine block moved or vanished.
func machineDoc(t *testing.T, out string) map[string]any {
	t.Helper()
	for _, doc := range strings.Split(out, "\n---\n") {
		var v map[string]any
		if err := yaml.Unmarshal([]byte(doc), &v); err != nil {
			t.Fatalf("rendered document must be valid YAML, got %v in:\n%s", err, doc)
		}
		if _, ok := v["machine"]; ok {
			return v
		}
	}
	t.Fatalf("render must contain a document with a machine: section:\n%s", out)
	return nil
}

// nestedMap walks a decoded YAML mapping along keys, reporting whether
// every hop exists and the final value is itself a mapping.
func nestedMap(doc map[string]any, keys ...string) (map[string]any, bool) {
	cur := doc
	for _, k := range keys {
		next, ok := cur[k].(map[string]any)
		if !ok {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// registryMirrorConfigView is the generic decode target for a rendered
// RegistryMirrorConfig document: typed enough to assert where keys sit
// (a wrong indent moves overridePath out of the endpoint entry), without
// depending on machinery internals the strict loader already covers.
type registryMirrorConfigView struct {
	Endpoints []struct {
		URL          string `yaml:"url"`
		OverridePath *bool  `yaml:"overridePath"`
	} `yaml:"endpoints"`
	SkipFallback *bool `yaml:"skipFallback"`
}

// Contract: a per-mirror overridePath renders onto every endpoint of the
// multidoc RegistryMirrorConfig (the typed document has no mirror-level
// form), and skipFallback lands at mirror level. This is the Harbor
// proxy-cache shape from the Talos pull-through-cache guide.
func TestContract_Machine_RegistryMirrors_OverridePath_Multidoc_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors":   harborStyleMirror(),
	})
	assertContains(t, out, "kind: RegistryMirrorConfig")

	// Pin the shape by parsing, not by substring: overridePath stamped
	// on the first endpoint only, or at an indent that lifts it out of
	// the endpoint entry, must fail here.
	var parsed *registryMirrorConfigView
	for _, doc := range strings.Split(out, "\n---\n") {
		if !strings.Contains(doc, "kind: RegistryMirrorConfig") {
			continue
		}
		var v registryMirrorConfigView
		if err := yaml.Unmarshal([]byte(doc), &v); err != nil {
			t.Fatalf("rendered RegistryMirrorConfig must be valid YAML, got %v in:\n%s", err, doc)
		}
		if parsed != nil {
			t.Fatal("expected exactly one RegistryMirrorConfig document — asserting only the last one would silently weaken the test")
		}
		parsed = &v

		// Pin decode validity too: the rendered RegistryMirrorConfig
		// document must load under machinery's strict decoder, or the
		// node would reject it. (The full render is a patch stream with
		// discovery placeholders, so only the typed document is fed to
		// the loader.)
		if _, err := configloader.NewFromBytes([]byte(doc)); err != nil {
			t.Fatalf("rendered RegistryMirrorConfig with overridePath must decode, got %v in:\n%s", err, doc)
		}
	}
	if parsed == nil {
		t.Fatal("render must contain a RegistryMirrorConfig document")
	}
	if len(parsed.Endpoints) != 2 {
		t.Fatalf("fixture carries two endpoints, got %d — the test stops detecting a first-endpoint-only overridePath regression without the second", len(parsed.Endpoints))
	}
	for i, ep := range parsed.Endpoints {
		if ep.OverridePath == nil || !*ep.OverridePath {
			t.Errorf("endpoint %d (%s) must carry overridePath: true stamped from the per-mirror key", i, ep.URL)
		}
	}
	if parsed.SkipFallback == nil || !*parsed.SkipFallback {
		t.Error("skipFallback: true must sit at mirror level")
	}
}

// Contract: on the legacy schema the same values land as per-mirror
// siblings of endpoints — machine.registries.mirrors.<name>.overridePath,
// the only shape the legacy schema has for them.
func TestContract_Machine_RegistryMirrors_OverridePath_Legacy_Cozystack(t *testing.T) {
	out := renderLegacyChart(t, cozystackChartPath, "cozystack/templates/controlplane.yaml", simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors":   harborStyleMirror(),
	})

	// Pin the shape by parsing, not by substring: a wrong indent turns
	// the keys into a YAML error or a mirror named "skipFallback" —
	// either way the navigation below fails, where substring checks
	// stayed green.
	doc := machineDoc(t, out)
	mirror, ok := nestedMap(doc, "machine", "registries", "mirrors", "docker.io")
	if !ok {
		t.Fatalf("machine.registries.mirrors[\"docker.io\"] must be a mapping in:\n%s", out)
	}
	endpoints, ok := mirror["endpoints"].([]any)
	if !ok || len(endpoints) != 2 {
		t.Fatalf("mirror must list both fixture endpoints, got %v", mirror["endpoints"])
	}
	got := make([]string, 0, len(endpoints))
	for _, e := range endpoints {
		s, ok := e.(string)
		if !ok {
			t.Fatalf("endpoint entries must be plain URL strings, got %v", e)
		}
		got = append(got, s)
	}
	for _, want := range []string{
		"https://mirror.example.com/v2/proxy-docker.io",
		"https://mirror2.example.com/v2/proxy-docker.io",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("endpoints must contain %s, got %v", want, got)
		}
	}
	if v, ok := mirror["overridePath"].(bool); !ok || !v {
		t.Errorf("overridePath: true must sit next to endpoints, got %v", mirror["overridePath"])
	}
	if v, ok := mirror["skipFallback"].(bool); !ok || !v {
		t.Errorf("skipFallback: true must sit next to endpoints, got %v", mirror["skipFallback"])
	}
}

// Contract: with neither key set the rendered output carries neither —
// existing values files render byte-identical output to before the knob
// existed.
func TestContract_Machine_RegistryMirrors_OverridePath_Unset_Omitted_Cozystack(t *testing.T) {
	t.Run("multidoc", func(t *testing.T) {
		out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"registryMirrors": map[string]any{
				"docker.io": map[string]any{"endpoints": []any{"https://mirror.gcr.io"}},
			},
		})
		assertNotContains(t, out, "overridePath")
		assertNotContains(t, out, "skipFallback")
	})
	t.Run("legacy", func(t *testing.T) {
		out := renderLegacyChart(t, cozystackChartPath, "cozystack/templates/controlplane.yaml", simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"registryMirrors": map[string]any{
				"docker.io": map[string]any{"endpoints": []any{"https://mirror.gcr.io"}},
			},
		})
		assertNotContains(t, out, "overridePath")
		assertNotContains(t, out, "skipFallback")
	})
}

// Contract: false is a stated choice and is emitted verbatim, matching the
// registryTLS.insecureSkipVerify behaviour — the knob can pin the default
// explicitly against a future chart default change.
func TestContract_Machine_RegistryMirrors_OverridePath_FalseIsEmitted_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"docker.io": map[string]any{
				"endpoints":    []any{"https://mirror.example.com/v2/proxy-docker.io"},
				"overridePath": false,
			},
		},
	})
	assertContains(t, out, "overridePath: false")
}

// Contract: same stated-choice emission for skipFallback — an explicit
// false must survive the render on both schemas, not be dropped by a
// truthiness check, so the knob can pin the default against a future
// chart default change. Mirrors the overridePath contract above.
func TestContract_Machine_RegistryMirrors_SkipFallback_FalseIsEmitted_Cozystack(t *testing.T) {
	mirror := map[string]any{
		"docker.io": map[string]any{
			"endpoints":    []any{"https://mirror.example.com/v2/proxy-docker.io"},
			"skipFallback": false,
		},
	}
	t.Run("multidoc", func(t *testing.T) {
		out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"registryMirrors":   mirror,
		})
		assertContains(t, out, "skipFallback: false")
	})
	t.Run("legacy", func(t *testing.T) {
		out := renderLegacyChart(t, cozystackChartPath, "cozystack/templates/controlplane.yaml", simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"registryMirrors":   mirror,
		})
		doc := machineDoc(t, out)
		m, ok := nestedMap(doc, "machine", "registries", "mirrors", "docker.io")
		if !ok {
			t.Fatalf("machine.registries.mirrors[\"docker.io\"] must be a mapping in:\n%s", out)
		}
		if v, ok := m["skipFallback"].(bool); !ok || v {
			t.Errorf("skipFallback: false must be emitted verbatim, got %v", m["skipFallback"])
		}
	})
}

// Contract: a non-bool overridePath (e.g. the YAML-ambiguous "yes") fails
// at render rather than emitting a scalar Talos rejects on decode.
func TestContract_Machine_RegistryMirrors_NonBoolOverridePath_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"docker.io": map[string]any{
				"endpoints":    []any{"https://mirror.example.com/v2/proxy-docker.io"},
				"overridePath": "yes",
			},
		},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a non-bool overridePath")
	}
	if !strings.Contains(err.Error(), "overridePath") {
		t.Errorf("error should name the offending key, got %v", err)
	}
}

// Contract: same fail-fast for a non-bool skipFallback — the guard is
// structurally identical to the overridePath one.
func TestContract_Machine_RegistryMirrors_NonBoolSkipFallback_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"docker.io": map[string]any{
				"endpoints":    []any{"https://mirror.example.com/v2/proxy-docker.io"},
				"skipFallback": "yes",
			},
		},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a non-bool skipFallback")
	}
	if !strings.Contains(err.Error(), "skipFallback") {
		t.Errorf("error should name the offending key, got %v", err)
	}
}

// Contract: a mapping endpoint ({url: ..., overridePath: ...}) is the
// shape the multidoc DOCUMENT uses, but the values knob keeps endpoints
// as plain strings with per-mirror settings next to them — the legacy
// schema has no per-endpoint form, so a per-endpoint values shape could
// not render there. The guard names the right shape instead of the
// confusing scheme message a map used to produce.
func TestContract_Machine_RegistryMirrors_MapEndpoint_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"docker.io": map[string]any{
				"endpoints": []any{map[string]any{"url": "https://mirror.example.com/v2/proxy-docker.io", "overridePath": true}},
			},
		},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a mapping endpoint")
	}
	if !strings.Contains(err.Error(), "plain URL strings") {
		t.Errorf("error should point at the per-mirror shape, got %v", err)
	}
}

// Contract: overridePath is an unknown key to Talos older than v1.3, and
// the strict node-side decode would reject the whole config for it, so
// the render fails fast on a pinned pre-1.3 contract.
func TestContract_Machine_RegistryMirrors_OverridePath_Pre13Contract_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"docker.io": map[string]any{
				"endpoints":    []any{"https://mirror.example.com/v2/proxy-docker.io"},
				"overridePath": true,
			},
		},
	}, "v1.2")
	if err == nil {
		t.Fatal("expected a fail-fast for overridePath on a pre-1.3 contract")
	}
	if !strings.Contains(err.Error(), "overridePath") {
		t.Errorf("error should name the offending key, got %v", err)
	}
	if !strings.Contains(err.Error(), "v1.3") {
		t.Errorf("error should name the version that introduced the key, got %v", err)
	}
}

// Contract: the overridePath version guard must also stay green on the
// passing side, so widening its boundary or dropping the overridePath-is-set
// term cannot ship silently. These versions take the legacy schema path.
func TestContract_Machine_RegistryMirrors_OverridePath_GuardPassingSide_Cozystack(t *testing.T) {
	t.Run("v1.2 default mirrors", func(t *testing.T) {
		out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"registryMirrors": map[string]any{
				"docker.io": map[string]any{"endpoints": []any{"https://mirror.gcr.io"}},
			},
		}, "v1.2")
		assertContains(t, out, "- https://mirror.gcr.io")
		assertNotContains(t, out, "overridePath")
	})
	for _, version := range []string{"v1.3", "v1.11"} {
		t.Run(version+" with overridePath", func(t *testing.T) {
			out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
				"advertisedSubnets": []any{testAdvertisedSubnet},
				"registryMirrors": map[string]any{
					"docker.io": map[string]any{
						"endpoints":    []any{"https://mirror.example.com/v2/proxy-docker.io"},
						"overridePath": true,
					},
				},
			}, version)
			doc := machineDoc(t, out)
			mirror, ok := nestedMap(doc, "machine", "registries", "mirrors", "docker.io")
			if !ok {
				t.Fatalf("machine.registries.mirrors[\"docker.io\"] must be a mapping in:\n%s", out)
			}
			if v, ok := mirror["overridePath"].(bool); !ok || !v {
				t.Errorf("overridePath: true must render on a %s contract, got %v", version, mirror["overridePath"])
			}
		})
	}
}

// Contract: skipFallback is an unknown key to Talos older than v1.9, and
// the strict node-side decode would reject the whole config for it, so
// the render fails fast on a pinned pre-1.9 contract.
func TestContract_Machine_RegistryMirrors_SkipFallback_Pre19Contract_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryMirrors": map[string]any{
			"docker.io": map[string]any{
				"endpoints":    []any{"https://mirror.example.com/v2/proxy-docker.io"},
				"skipFallback": true,
			},
		},
	}, "v1.8")
	if err == nil {
		t.Fatal("expected a fail-fast for skipFallback on a pre-1.9 contract")
	}
	if !strings.Contains(err.Error(), "skipFallback") {
		t.Errorf("error should name the offending key, got %v", err)
	}
	if !strings.Contains(err.Error(), "v1.9") {
		t.Errorf("error should name the version that introduced the key, got %v", err)
	}
}

// Contract: the skipFallback version guard must also stay green on the
// passing side, or a widened/dropped condition (<1.10.0-0, or dropping
// the skipFallback-is-set term) would ship silently: v1.8 renders with
// default mirrors, and v1.9/v1.11 render with skipFallback set. These
// versions take the legacy schema path, so the guard fires against
// $.TalosVersion there, not on the multidoc documents.
func TestContract_Machine_RegistryMirrors_SkipFallback_GuardPassingSide_Cozystack(t *testing.T) {
	t.Run("v1.8 default mirrors", func(t *testing.T) {
		out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
			"advertisedSubnets": []any{testAdvertisedSubnet},
			"registryMirrors": map[string]any{
				"docker.io": map[string]any{"endpoints": []any{"https://mirror.gcr.io"}},
			},
		}, "v1.8")
		assertContains(t, out, "- https://mirror.gcr.io")
		assertNotContains(t, out, "skipFallback")
	})
	for _, version := range []string{"v1.9", "v1.11"} {
		t.Run(version+" with skipFallback", func(t *testing.T) {
			out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
				"advertisedSubnets": []any{testAdvertisedSubnet},
				"registryMirrors": map[string]any{
					"docker.io": map[string]any{
						"endpoints":    []any{"https://mirror.example.com/v2/proxy-docker.io"},
						"skipFallback": true,
					},
				},
			}, version)
			doc := machineDoc(t, out)
			mirror, ok := nestedMap(doc, "machine", "registries", "mirrors", "docker.io")
			if !ok {
				t.Fatalf("machine.registries.mirrors[\"docker.io\"] must be a mapping in:\n%s", out)
			}
			if v, ok := mirror["skipFallback"].(bool); !ok || !v {
				t.Errorf("skipFallback: true must render on a %s contract, got %v", version, mirror["skipFallback"])
			}
		})
	}
}

// Contract: Talos states the fallback key cannot be used for TLS config,
// so the chart refuses it instead of emitting a document Talos ignores.
func TestContract_Machine_RegistryTLS_FallbackKey_Fails_Cozystack(t *testing.T) {
	err := renderCozystackExpectError(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS":       map[string]any{"*": map[string]any{"insecureSkipVerify": true}},
	})
	if err == nil {
		t.Fatal("expected a fail-fast for a registryTLS fallback key")
	}
	if !strings.Contains(err.Error(), "*") {
		t.Errorf("error should name the offending key, got %v", err)
	}
}

// Contract: registryTLS is keyed by the endpoint host, and an endpoint on
// an IPv6 literal carries the bracketed host:port form Talos itself
// documents. `[` opens a YAML flow sequence, so the key has to be emitted
// quoted on both schemas — pinned by decoding the render, not by matching
// a substring.
func TestContract_Machine_RegistryTLS_IPv6EndpointHost_Multidoc_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS": map[string]any{
			"[2001:db8::1]:5000": map[string]any{"insecureSkipVerify": true},
		},
	})
	for _, doc := range strings.Split(out, "\n---\n") {
		var v any
		if err := yaml.Unmarshal([]byte(doc), &v); err != nil {
			t.Fatalf("rendered document must be valid YAML, got %v in:\n%s", err, doc)
		}
	}
	assertContains(t, out, "kind: RegistryTLSConfig")
}

func TestContract_Machine_RegistryTLS_IPv6EndpointHost_Legacy_Cozystack(t *testing.T) {
	out := renderLegacyChart(t, cozystackChartPath, "cozystack/templates/controlplane.yaml", simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS": map[string]any{
			"[2001:db8::1]:5000": map[string]any{"insecureSkipVerify": true},
		},
	})
	var v any
	if err := yaml.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("legacy render with an IPv6 endpoint host must be valid YAML, got %v", err)
	}
}

// Contract: the ordinary host:port form stays bare — toYaml quotes only
// where YAML requires it, so the readable output operators are used to
// does not regress into everything-quoted.
func TestContract_Machine_RegistryTLS_PlainHostStaysBare_Multidoc_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, simpleNicLookup(), map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"registryTLS": map[string]any{
			"mirror.example.invalid:5000": map[string]any{"insecureSkipVerify": true},
		},
	})
	assertContains(t, out, "name: mirror.example.invalid:5000")
}

// Contract: cozystack turns off the zfs-service shutdown export by
// default. `zpool export` blocks in D-state while DRBD holds the zvols;
// SIGKILL cannot end it, the process keeps the service's PID namespace
// alive, and the node hangs in `rebooting` on every reboot, upgrade and
// reset.
func TestContract_Machine_ZFSExport_DisabledByDefault_Cozystack(t *testing.T) {
	for _, cell := range cozystackCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertContains(t, out, "kind: ExtensionServiceConfig")
			assertContains(t, out, "name: zfs-service")
			assertContains(t, out, "ZFS_EXPORT_TIMEOUT=0")
		})
	}
}

// Contract: zfs.exportOnShutdown: true drops the document, restoring the
// extension's own export for pools that sit on dm-crypt devices.
func TestContract_Machine_ZFSExport_DocumentAbsentWhenEnabled_Cozystack(t *testing.T) {
	out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
		"advertisedSubnets": []any{testAdvertisedSubnet},
		"zfs":               map[string]any{"exportOnShutdown": true},
	})
	assertNotContains(t, out, "ExtensionServiceConfig")
	assertNotContains(t, out, "ZFS_EXPORT_TIMEOUT")
}

func TestContract_Machine_ZFSExport_AbsentOnGeneric(t *testing.T) {
	for _, cell := range genericCells() {
		t.Run(cell.name, func(t *testing.T) {
			out := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)
			assertNotContains(t, out, "ExtensionServiceConfig")
		})
	}
}

// Contract: the document survives the apply pipeline on both schemas and
// the result loads in machinery. A node body that restates the document,
// as one written by `talm template -I` does, must not produce a second
// one: Talos rejects duplicate identities.
func TestContract_Machine_ZFSExport_LoadsThroughApplyPath_Cozystack(t *testing.T) {
	const nodeBody = `apiVersion: v1alpha1
kind: ExtensionServiceConfig
name: zfs-service
environment:
  - ZFS_EXPORT_TIMEOUT=0
`

	for _, cell := range cozystackControlplaneCells() {
		contract := cell.talosVersion
		if contract == "" {
			contract = "v1.11"
		}

		t.Run(cell.name, func(t *testing.T) {
			chart := renderChartTemplate(t, cell.chartPath, cell.templateFile, cell.talosVersion)

			rendered, err := applyPatchesAndRenderConfig(
				Options{KubernetesVersion: "v1.34.3", TalosVersion: contract, Full: true},
				[]string{chart})
			if err != nil {
				t.Fatalf("applyPatchesAndRenderConfig: %v", err)
			}

			nonFull, err := applyPatchesAndRenderConfig(
				Options{KubernetesVersion: "v1.34.3", TalosVersion: contract},
				[]string{chart})
			if err != nil {
				t.Fatalf("applyPatchesAndRenderConfig (non-full): %v", err)
			}

			bodyFile := filepath.Join(t.TempDir(), "node.yaml")
			if err := os.WriteFile(bodyFile, []byte(nodeBody), 0o600); err != nil {
				t.Fatal(err)
			}

			merged, err := MergeFileAsPatch(rendered, bodyFile)
			if err != nil {
				t.Fatalf("MergeFileAsPatch: %v", err)
			}

			for name, out := range map[string][]byte{"rendered": rendered, "non-full": nonFull, "merged": merged} {
				if got := strings.Count(string(out), "kind: ExtensionServiceConfig"); got != 1 {
					t.Errorf("%s config carries %d ExtensionServiceConfig documents, want 1\n%s", name, got, out)
				}
			}

			for name, out := range map[string][]byte{"rendered": rendered, "merged": merged} {
				if _, err := configloader.NewFromBytes(out); err != nil {
					t.Errorf("Talos refuses the %s config: %v", name, err)
				}
			}
		})
	}
}

// Contract: the chart has no values schema, so a non-boolean
// exportOnShutdown is refused instead of read by template truthiness,
// where a quoted "false" is truthy and would drop the document.
func TestContract_Machine_ZFSExport_NonBoolFails_Cozystack(t *testing.T) {
	for name, v := range map[string]any{"quoted false": "false", "quoted true": "true", "number": 0} {
		t.Run(name, func(t *testing.T) {
			err := renderCozystackExpectError(t, helmEngineEmptyLookup, map[string]any{
				"advertisedSubnets": []any{testAdvertisedSubnet},
				"zfs":               map[string]any{"exportOnShutdown": v},
			})
			if err == nil {
				t.Fatalf("expected a fail-fast for exportOnShutdown %#v", v)
			}
			if !strings.Contains(err.Error(), "zfs.exportOnShutdown must be true or false") {
				t.Errorf("error should name the field and the accepted values, got %v", err)
			}
		})
	}
}

func TestContract_Machine_ZFSExport_NonMapZFSFails_Cozystack(t *testing.T) {
	for name, v := range map[string]any{"string": "foo", "false": false, "list": []any{}} {
		t.Run(name, func(t *testing.T) {
			err := renderCozystackExpectError(t, helmEngineEmptyLookup, map[string]any{
				"advertisedSubnets": []any{testAdvertisedSubnet},
				"zfs":               v,
			})
			if err == nil {
				t.Fatalf("expected a fail-fast for zfs %#v", v)
			}
			if !strings.Contains(err.Error(), "zfs must be a mapping") {
				t.Errorf("error should explain zfs must be a mapping, got %v", err)
			}
		})
	}
}

// Contract: an unset knob keeps the default, whether zfs is absent,
// empty, or left as `zfs:` with nothing after it.
func TestContract_Machine_ZFSExport_UnsetKeepsDefault_Cozystack(t *testing.T) {
	for name, v := range map[string]any{"nil": nil, "empty map": map[string]any{}, "nil knob": map[string]any{"exportOnShutdown": nil}} {
		t.Run(name, func(t *testing.T) {
			out := renderCozystackWith(t, helmEngineEmptyLookup, map[string]any{
				"advertisedSubnets": []any{testAdvertisedSubnet},
				"zfs":               v,
			})
			assertContains(t, out, "ZFS_EXPORT_TIMEOUT=0")
		})
	}
}
