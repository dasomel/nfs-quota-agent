/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ui

import "github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"

// D17: agent imports ui, so ui cannot import the agent's annotation constants.
// They are repeated here and TestAnnotationKeysMatchAgent fails if they drift.
const (
	annotationQuotaStatus        = "nfs.io/quota-status"
	annotationQuotaStatusReason  = "nfs.io/quota-status-reason"
	annotationEnforcedLimitBytes = "nfs.io/enforced-limit-bytes"
	quotaStatusFailed            = "failed"
)

type reasonText struct {
	Explanation string `json:"explanation"`
	NextStep    string `json:"nextStep"`
}

// Values of reasonEntry.LimitInForce.
const (
	limitNone     = "none"
	limitPrevious = "previous"
	limitUnknown  = "unknown"
)

type reasonEntry struct {
	// D29: the "Is a limit in force?" column of the contract table. The page
	// orders failed volumes by it, so it holds no list of reason names.
	LimitInForce string     `json:"limitInForce"`
	EN           reasonText `json:"en"`
	KO           reasonText `json:"ko"`
}

// D18: one catalogue, served by /api/quota-reasons so the page does not keep a second
// copy. The text follows the reason table in docs/integration-contract.md; the
// page treats an unknown or missing reason as EnforcementFailed, as that
// document says. HAStandby is not in the table: ensureQuota normally returns it
// without writing it to a PV, but a takeover (retireStaleMapping) that finds the
// node on standby mid-apply does write it.
var reasonCatalogue = map[string]reasonEntry{
	v1alpha1.ReasonLimitsNotEnforced: {
		LimitInForce: limitNone,
		EN: reasonText{"The filesystem has no quota or accepts limits without enforcing them, so no limit is in force.",
			"Node administrator: enable quota enforcement on the NFS server filesystem (see the README)."},
		KO: reasonText{"파일시스템에 쿼터가 없거나, 한도를 받기만 하고 강제하지 않아 적용 중인 한도가 없습니다.",
			"노드 관리자: NFS 서버 파일시스템에서 쿼터 강제를 켜세요(README 참고)."},
	},
	v1alpha1.ReasonUnsafeShrinkRejected: {
		LimitInForce: limitPrevious,
		EN: reasonText{"The new limit is below current usage, or usage could not be read; the previous limit stays if there was one.",
			"Tenant: free space or request more. Administrator: if usage cannot be read, find out why."},
		KO: reasonText{"새 한도가 현재 사용량보다 작거나 사용량을 읽지 못했습니다. 이전 한도가 있었다면 그대로 유지됩니다.",
			"테넌트: 공간을 비우거나 더 큰 용량을 요청하세요. 관리자: 사용량을 읽지 못하는 경우 원인을 확인하세요."},
	},
	v1alpha1.ReasonEnforcementFailed: {
		LimitInForce: limitUnknown,
		EN: reasonText{"Setting the limit or reading it back failed; whether a limit is in force is unknown.",
			"Administrator: check the agent log."},
		KO: reasonText{"한도 설정 또는 다시 읽기에 실패했습니다. 한도가 적용 중인지는 알 수 없습니다.",
			"관리자: 에이전트 로그를 확인하세요."},
	},
	v1alpha1.ReasonUnsafePath: {
		LimitInForce: limitPrevious,
		EN: reasonText{"The PV's path leaves the export, is the export itself, goes through a symbolic link, or is not a directory; the agent does not apply quotas there. The previous limit stays if there was one.",
			"Administrator: point the PV at a real directory inside the export."},
		KO: reasonText{"PV 경로가 export를 벗어나거나, export 자체이거나, 심볼릭 링크를 거치거나, 디렉토리가 아닙니다. 에이전트는 그런 경로에 쿼터를 적용하지 않습니다. 이전 한도가 있었다면 그대로 유지됩니다.",
			"관리자: PV가 export 안의 실제 디렉토리를 가리키게 하세요."},
	},
	v1alpha1.ReasonPathOverlap: {
		LimitInForce: limitPrevious,
		EN: reasonText{"The PV's directory contains another volume's, or its path is outside the server path and maps onto one by name; the agent does not apply a quota there. The previous limit stays if there was one.",
			"Administrator: give each volume its own directory, not above another's, and check the server path setting."},
		KO: reasonText{"PV 디렉토리가 다른 볼륨의 디렉토리를 포함하거나, 서버 경로 밖의 경로가 이름만으로 그 디렉토리에 매핑됩니다. 에이전트는 그런 경로에 쿼터를 적용하지 않습니다. 이전 한도가 있었다면 그대로 유지됩니다.",
			"관리자: 볼륨마다 다른 볼륨을 포함하지 않는 자체 디렉토리를 주고, 서버 경로 설정을 확인하세요."},
	},
	v1alpha1.ReasonFilesystemUnavailable: {
		LimitInForce: limitNone,
		EN: reasonText{"The volume's directory is gone, so no limit is in force.",
			"Administrator: check the volume's directory on the NFS server."},
		KO: reasonText{"볼륨의 디렉토리가 없어 적용 중인 한도가 없습니다.",
			"관리자: NFS 서버에서 볼륨 디렉토리를 확인하세요."},
	},
	v1alpha1.ReasonPolicyUnavailable: {
		LimitInForce: limitPrevious,
		EN: reasonText{"The agent could not read the QuotaPolicy objects or PVC labels that decide this volume; the limit already on the path is unchanged (unknown if it could not be read).",
			"Usually clears by itself. Otherwise, administrator: check the agent's API access and RBAC."},
		KO: reasonText{"이 볼륨의 크기를 정하는 QuotaPolicy 객체나 PVC 라벨을 읽지 못했습니다. 경로에 이미 있는 한도는 그대로입니다(읽지 못한 경우는 알 수 없음).",
			"보통 저절로 해소됩니다. 계속되면 관리자: 에이전트의 API 접근과 RBAC를 확인하세요."},
	},
	v1alpha1.ReasonProjectIDExhausted: {
		LimitInForce: limitPrevious,
		EN: reasonText{"No free project ID was found; the previous limit stays if there was one.",
			"Administrator: check the agent log and the project ID mappings on the NFS server."},
		KO: reasonText{"사용 가능한 프로젝트 ID를 찾지 못했습니다. 이전 한도가 있었다면 그대로 유지됩니다.",
			"관리자: 에이전트 로그와 NFS 서버의 프로젝트 ID 매핑을 확인하세요."},
	},
	v1alpha1.ReasonStorageClassBindingPathFallbackRejected: {
		LimitInForce: limitPrevious,
		EN: reasonText{"A QuotaPolicy restricted by StorageClass applies, but the PV path is not under config.nfsServerPath; the previous limit stays if there was one.",
			"Administrator: correct config.nfsServerPath."},
		KO: reasonText{"StorageClass로 제한된 QuotaPolicy가 적용되지만 PV 경로가 config.nfsServerPath 아래에 없습니다. 이전 한도가 있었다면 그대로 유지됩니다.",
			"관리자: config.nfsServerPath를 바로잡으세요."},
	},
	v1alpha1.ReasonHAStandby: {
		LimitInForce: limitPrevious,
		EN: reasonText{"This agent instance is on HA standby and refused to change the quota.",
			"Administrator: check the active agent instance."},
		KO: reasonText{"이 에이전트 인스턴스는 HA 대기 상태라 쿼터를 변경하지 않았습니다.",
			"관리자: 활성 에이전트 인스턴스를 확인하세요."},
	},
}
