/*
 * Copyright 2026 Red Hat, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package nmstate

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	nmstateshared "github.com/nmstate/kubernetes-nmstate/api/shared"
	nmstatev1 "github.com/nmstate/kubernetes-nmstate/api/v1"

	ovsdpdkoperatorv1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsdpdkoperator/v1alpha1"
)

func RenderNNCPFromBB(
	bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding,
	removal bool,
) *nmstatev1.NodeNetworkConfigurationPolicy {

	connState := "up"
	if removal {
		connState = "absent"
	}

	return &nmstatev1.NodeNetworkConfigurationPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: nncpNameFromBB(bb),
		},
		Spec: nmstateshared.NodeNetworkConfigurationPolicySpec{
			NodeSelector: bb.Spec.NodeSelector,
			DesiredState: nncpDesiredStateFromBB(bb, connState),
		},
	}
}

func ShortHashStringMap(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	h := sha256.New()
	var lenBuf [8]byte

	writeString := func(s string) {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
		h.Write(lenBuf[:])
		h.Write([]byte(s))
	}

	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(keys)))
	h.Write(lenBuf[:])

	for _, k := range keys {
		writeString(k)
		writeString(m[k])
	}

	sum := h.Sum(nil)
	encoded := base64.RawURLEncoding.EncodeToString(sum[:5])
	return strings.ToLower(encoded[:6])
}

func nncpNameFromBB(bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding) string {
	return fmt.Sprintf("ovs-dpdk-%s-%s", bb.Name, ShortHashStringMap(bb.Spec.NodeSelector))
}

func nncpDesiredStateFromBB(
	bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding,
	state string,
) nmstateshared.State {
	return nmstateshared.State{
		Raw: rawStateFromBB(bb, state),
	}
}

func rawStateFromBB(
	bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding,
	state string,
) []byte {
	dpdkPortName := portName(bb.Spec.Uplink.Interface.Pci, bb.Spec.BridgeName)

	return []byte(fmt.Sprintf(
		`interfaces:
- dpdk:
    devargs: %s
  mtu: %d
  name: %s
  state: %s
  type: ovs-interface
- bridge:
    allow-extra-ports: true
    options:
      datapath: netdev
    port:
    - name: %s
  name: %s
  state: %s
  type: ovs-bridge
ovs-db:
  other_config:
    dpdk-extra: -a 0000:00:00.0 --log-level debug
    dpdk-init: "true"
`,
		bb.Spec.Uplink.Interface.Pci,
		bb.Spec.Mtu,
		dpdkPortName,
		state,
		dpdkPortName,
		bb.Spec.BridgeName,
		state,
	))
}

func portName(pciAddress, bridgeName string) string {
	return fmt.Sprintf("ovs-dpdk-port-%x%x", hashId(pciAddress), hashId(bridgeName))
}

func hashId(name string) string {
	sum := sha256.Sum256([]byte(name))
	return fmt.Sprintf("%x", sum[:2])[:3]
}

func ConditionReached(condition *nmstateshared.Condition) bool {
	return condition != nil && condition.Status == corev1.ConditionTrue
}
