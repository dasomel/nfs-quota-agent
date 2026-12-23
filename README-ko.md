# NFS Quota Agent

[English](README.md) | 한국어

[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/dasomel/nfs-quota-agent/badge)](https://scorecard.dev/viewer/?uri=github.com/dasomel/nfs-quota-agent)

NFS 기반 PersistentVolume에 대해 파일시스템 프로젝트 쿼타를 자동으로 적용하는 Kubernetes 에이전트입니다. NFS 서버 노드에서 실행되며 파일시스템 레벨에서 스토리지 제한을 적용합니다. **XFS**, **ext4**, **Btrfs** 파일시스템을 지원합니다.

> **프로젝트 상태: Beta.** XFS, ext4, Btrfs 쿼타 적용 핵심 기능은 완성되어 CI에서 실제 커널로 검증되며([docs/IMPLEMENTATION-STATUS.md](docs/IMPLEMENTATION-STATUS.md) 참조), 릴리스는 서명되고 재현 가능합니다. `QuotaPolicy` CRD는 아직 `v1alpha1`이며 v1.0 이전에 호환되지 않게 변경될 수 있습니다. 프로덕션에서는 차트 버전을 고정하고 [CNCF 준비 현황](docs/cncf-readiness-draft.md)을 확인하세요.

## 개요

Kubernetes에서 NFS 기반 스토리지([csi-driver-nfs](https://github.com/kubernetes-csi/csi-driver-nfs) 또는 [nfs-subdir-external-provisioner](https://github.com/kubernetes-sigs/nfs-subdir-external-provisioner) 등)를 사용할 때, PersistentVolumeClaim에 정의된 스토리지 쿼타는 파일시스템 레벨에서 적용되지 않습니다. 이 에이전트는 다음과 같은 방식으로 이 문제를 해결합니다:

1. 클러스터의 NFS PersistentVolume 감시
2. PV 용량에 기반한 프로젝트 쿼타 자동 적용 (XFS, ext4, Btrfs 지원)
3. PV 어노테이션을 통한 쿼타 상태 추적

## 사전 요구사항

- Kubernetes 클러스터 (v1.29+; 차트는 QuotaPolicy CRD를 항상 설치하며, 이 CRD의 검증 규칙이 CEL `quantity()` 라이브러리를 사용합니다. 검증된 환경은 kind 1.32·kind 1.37(XFS만)·k3s 1.34(CI Air-Gap E2E)와 k3s 1.35·1.36(수동)입니다 — [`hack/compatibility-matrix.json`](hack/compatibility-matrix.json) 참고)
- **XFS**, **ext4** 또는 **Btrfs** 파일시스템의 NFS 서버
- NFS export 파일시스템에 프로젝트 쿼타 활성화 (Btrfs의 경우 qgroup 쿼타)
- 에이전트는 반드시 NFS 서버 노드에서 실행

### 지원 파일시스템

| 파일시스템 | 쿼타 도구 | 마운트 옵션 | 최소 커널 버전 | 비고 |
|------------|-----------|-------------|----------------|------|
| XFS | `xfs_quota` | `prjquota` | 2.6+ | |
| ext4 | `setquota` | `prjquota` | 4.5+ | |
| Btrfs | `btrfs` | N/A | 3.4+ | qgroup 기반; 'btrfs quota enable' 필요; 대상은 반드시 서브볼륨이어야 함 |

### 프로젝트 쿼타 활성화

#### XFS 파일시스템

```bash
# XFS는 새로 마운트할 때만 쿼타 옵션을 읽습니다. "remount,prjquota"는 성공으로
# 끝나지만 아무것도 바꾸지 않습니다. 에이전트를 포함해 파일시스템을 사용하는
# 모든 것을 먼저 중지하십시오(아래 "에이전트를 먼저 중지" 참고).
umount /data
mount -o prjquota /dev/sdb1 /data
```

영구 설정을 위해 `/etc/fstab`에 추가:
```
/dev/sdb1  /data  xfs  defaults,prjquota  0 0
```

#### ext4 파일시스템

```bash
# 프로젝트 쿼타 기능 활성화 (1회성, 언마운트 필요, 에이전트를 먼저 중지)
umount /data
tune2fs -O project,quota /dev/sdb1
mount -o prjquota /dev/sdb1 /data
```

ext4에서도 `mount -o remount,prjquota`를 사용하지 마십시오. 마운트 목록에는 옵션이 표시되지만 리밋은 여전히 강제되지 않습니다. 파일시스템에 이미 이 기능이 있는데 옵션 없이 마운트되어 있다면, `quotaon -P /data`로 다음 마운트 전까지 강제를 켤 수 있습니다.

영구 설정을 위해 `/etc/fstab`에 추가:
```
/dev/sdb1  /data  ext4  defaults,prjquota  0 0
```

**참고:** ext4 프로젝트 쿼타는 Linux 커널 4.5+와 e2fsprogs 1.43+ 버전이 필요합니다.

#### 에이전트를 먼저 중지

실행 중인 에이전트 파드는 export를 자체적으로 마운트하고 있습니다. 이 상태에서 호스트의 `umount`와 `mount -o prjquota`는 성공으로 끝나지만, 파일시스템이 실제로 내려간 적이 없어 강제되지 않는 상태가 그대로 유지됩니다. 언마운트하기 전에 릴리스를 제거하거나 노드를 `nodeSelector` 대상에서 빼서 파드를 노드에서 내리고, 작업 후 다시 설치하십시오. 파일시스템에 이미 설정된 쿼타는 유지됩니다. ext4의 `quotaon -P`는 언마운트가 필요 없으며 에이전트 실행 중에도 동작합니다.

#### 리밋이 강제되는지 확인

마운트 옵션만으로는 커널이 프로젝트 리밋을 강제하는지 알 수 없습니다. 커널에 직접 확인하십시오. XFS와 ext4 모두에서 동작합니다.

```bash
xfs_quota -x -f -c 'state -p' /data
# Project quota state on /data (/dev/sdb1)
#   Accounting: ON
#   Enforcement: ON
```

에이전트도 시작할 때와 매 동기화마다 같은 확인을 합니다(btrfs는 쿼타 활성화 여부를 확인합니다). 리밋이 강제되지 않는 동안 에이전트는 계속 실행되지만 Ready 상태가 아니며, 해당 PV를 `failed`로 표시하고 쿼타를 적용하지 않습니다. 강제가 켜지면 스스로 복구합니다. 실행 중에 강제가 꺼지면 다음 동기화 전까지 PV가 `applied`로 보일 수 있습니다. 확인 자체를 실행할 수 없으면(예: 바이너리를 직접 실행하는 호스트에 `xfs_quota`가 없는 경우) 경고 로그를 남기고 마지막으로 확인한 상태를 유지합니다. 한 번도 확인에 성공하지 못했다면 강제되는 것으로 간주합니다.

**보안 참고:** ext4 프로젝트 쿼타의 하드 리밋은 `CAP_SYS_RESOURCE` 권한(root)을 가진 프로세스에는 적용되지 않습니다 — 커널의 `ignore_hardlimit()`(`fs/quota/dquot.c`)가 이 경우 리밋을 무시합니다. `no_root_squash`가 설정된 NFS export에서는 `knfsd`가 클라이언트로부터 전달받은 자격증명(uid/gid)으로 쓰기를 수행하므로, root로 실행되는 테넌트 워크로드는 ext4 쿼타를 그대로 우회하게 됩니다. XFS와 Btrfs는 쓰기 주체의 권한과 무관하게 리밋을 강제합니다. ext4 export에는 `root_squash`(기본값)를 사용하고 테넌트 워크로드는 비-root로 실행하거나, root로 실행되거나 신뢰할 수 없는 워크로드가 예상되는 경우 XFS/Btrfs를 사용하세요.

#### Btrfs 파일시스템

Btrfs는 qgroup 쿼타를 사용하므로 별도의 마운트 옵션이 필요하지 않습니다. Btrfs 파일시스템에서 쿼타를 활성화하려면 다음과 같이 실행합니다:

```bash
# 파일시스템에서 쿼타 활성화
btrfs quota enable /data
```

**참고:** Btrfs 쿼타는 qgroup 기반이며, 쿼타를 적용할 대상 디렉토리는 반드시 서브볼륨(subvolume)이어야 합니다. 에이전트는 대상 디렉토리가 서브볼륨인지 확인하며, 서브볼륨이 아닐 경우 에러를 반환합니다.

## 설치

### 1. NFS 서버 노드에 레이블 추가

```bash
kubectl label node <nfs-server-node> nfs-server=true
```

### 2. 컨테이너 이미지 빌드 및 푸시

```bash
# 로컬 빌드
make build

# Docker 이미지 빌드 및 푸시
make docker-build docker-push REGISTRY=your-registry.io VERSION=v1.0.0

# 또는 멀티 아키텍처 이미지 빌드
make docker-buildx REGISTRY=your-registry.io VERSION=v1.0.0
```

### 3. Kubernetes에 배포

#### Helm Chart 사용

```bash
# 기본값으로 설치
helm install nfs-quota-agent ./charts/nfs-quota-agent \
  --namespace nfs-quota-agent \
  --create-namespace

# 커스텀 값으로 설치
helm install nfs-quota-agent ./charts/nfs-quota-agent \
  --namespace nfs-quota-agent \
  --create-namespace \
  --set config.nfsBasePath=/export \
  --set config.nfsServerPath=/data \
  --set nfsExport.hostPath=/data \
  --set config.provisionerName=cluster.local/nfs-subdir-external-provisioner

# 커스텀 values 파일로 설치
helm install nfs-quota-agent ./charts/nfs-quota-agent \
  --namespace nfs-quota-agent \
  --create-namespace \
  -f my-values.yaml

# 업그레이드
helm upgrade nfs-quota-agent ./charts/nfs-quota-agent \
  --namespace nfs-quota-agent

# 삭제
helm uninstall nfs-quota-agent -n nfs-quota-agent
```

#### Helm Chart Values

| 키 | 기본값 | 설명 |
|----|--------|------|
| `image.repository` | `ghcr.io/dasomel/nfs-quota-agent` | 이미지 저장소 |
| `image.tag` | `""` (appVersion) | 이미지 태그 |
| `config.nfsBasePath` | `/export` | 컨테이너 내 마운트 경로 |
| `config.nfsServerPath` | `/data` | NFS 서버 export 경로 |
| `config.provisionerName` | `nfs.csi.k8s.io` | 필터링할 프로비저너 |
| `config.processAllNFS` | `false` | 모든 NFS PV 처리 여부 |
| `config.syncInterval` | `30s` | 동기화 주기 |
| `kubeAPI.qps` / `kubeAPI.burst` | unset | Kubernetes API 클라이언트 제한; 미설정 시 바이너리 기본값 (50/100) |
| `config.metricsAddr` | `:9090` | 메트릭 서버 주소 |
| `webUI.enabled` | `false` | 웹 UI 대시보드 활성화 |
| `webUI.addr` | `:8080` | 웹 UI 리슨 주소 |
| `webUI.auth.existingSecret` | `""` | 대시보드 API 베어러 토큰을 담은 기존 Secret. 비어 있으면 API에 인증 없음 |
| `webUI.auth.secretKey` | `token` | 해당 Secret의 키 |
| `audit.enabled` | `false` | 감사 로깅 활성화 |
| `audit.logPath` | `/var/log/nfs-quota-agent/audit.log` | 감사 로그 파일 경로 |
| `cleanup.enabled` | `false` | 고아 디렉토리 자동 정리 활성화 |
| `cleanup.interval` | `1h` | 정리 실행 주기 |
| `cleanup.gracePeriod` | `24h` | 삭제 전 유예 기간 |
| `cleanup.dryRun` | `true` | 드라이런 모드 (실제 삭제 안함) |
| `history.enabled` | `false` | 사용량 히스토리 추적 활성화 |
| `history.path` | `/var/lib/nfs-quota-agent/history.json` | 히스토리 파일 경로 |
| `history.interval` | `5m` | 히스토리 스냅샷 주기 |
| `history.retention` | `720h` | 히스토리 보관 기간 (30일) |
| `policy.enabled` | `false` | 웹 UI의 자문(advisory)용 네임스페이스 쿼터 정책/위반 조회 활성화 (정보 제공용, 실제 쿼터 크기에는 영향 없음) |
| `events.enabled` | `false` | PV별 쿼터 처리 결과를 `events.k8s.io/v1` Kubernetes Event로 발행 ([ADR-0002](docs/adr/0002-kubernetes-events-and-retry-metrics.md) 참조); true일 때만 `events.k8s.io` create/patch ClusterRole 규칙도 함께 렌더링됨 — 권한 확장 변경이므로 멀티테넌트 클러스터에서는 활성화 전 리뷰 필요 |
| `nfsExport.hostPath` | `/data` | NFS export 호스트 경로 |
| `nodeSelector` | `nfs-server: "true"` | 노드 셀렉터 |
| `service.enabled` | `true` | 메트릭 서비스 활성화 |
| `service.type` | `ClusterIP` | 서비스 타입 |
| `service.port` | `9090` | 서비스 포트 |
| `resources.limits.memory` | `128Mi` | 메모리 제한 |
| `resources.limits.cpu` | `100m` | CPU 제한 |
| `resources.requests.memory` | `64Mi` | 메모리 요청량 |
| `resources.requests.cpu` | `50m` | CPU 요청량 |
| `image.pullPolicy` | `IfNotPresent` | 이미지 풀 정책 |
| `metrics.serviceMonitor.enabled` | `false` | 프로메테우스 ServiceMonitor 활성화 |
| `metrics.serviceMonitor.interval` | `""` | 메트릭 수집 주기 |
| `metrics.serviceMonitor.scrapeTimeout` | `""` | 메트릭 수집 타임아웃 |
| `metrics.serviceMonitor.labels` | `{}` | ServiceMonitor 라벨 |
| `metrics.prometheusRule.enabled` | `false` | 프로메테우스 경보 룰 활성화 |
| `metrics.prometheusRule.labels` | `{}` | PrometheusRule 라벨 |
| `dashboard.enabled` | `false` | Grafana 대시보드 ConfigMap 배포 |
| `dashboard.labels` | `{}` | 대시보드 ConfigMap 추가 라벨 |
| `dashboard.annotations` | `{}` | 대시보드 ConfigMap 어노테이션 |
| `podDisruptionBudget.enabled` | `false` | PodDisruptionBudget 활성화 |
| `podDisruptionBudget.minAvailable` | `1` | 최소 가용 팟 개수 |
| `networkPolicy.enabled` | `false` | NetworkPolicy 활성화 |
| `networkPolicy.annotations` | `{}` | NetworkPolicy 어노테이션 |
| `networkPolicy.ingress.from` | `[]` | 선택적 인그레스 'from' 셀렉터 목록 (빈 목록 시 모든 소스 허용) |
| `networkPolicy.egress.enabled` | `false` | NetworkPolicy 이그레스 규칙 활성화 (DNS UDP/TCP 53 및 API 서버) |
| `networkPolicy.egress.apiServer` | `[]` | 허용할 API 서버 CIDR/포트 목록 (빈 목록 시 모든 목적지 허용) |



## 설정

### 명령줄 플래그

| 플래그 | 기본값 | 설명 |
|--------|--------|------|
| `--kubeconfig` | (클러스터 내부) | kubeconfig 파일 경로 |
| `--kube-api-qps` | `50` | Kubernetes API 클라이언트 QPS (> 0) |
| `--kube-api-burst` | `100` | Kubernetes API 클라이언트 버스트 (>= 1; QPS보다 작아도 허용) |
| `--nfs-base-path` | `/export` | 컨테이너 내 NFS export 마운트 로컬 경로 |
| `--nfs-server-path` | `/data` | NFS 서버의 export 경로 |
| `--provisioner-name` | `cluster.local/nfs-subdir-external-provisioner` | PV 필터링용 프로비저너 이름 (csi-driver-nfs는 `nfs.csi.k8s.io`) |
| `--process-all-nfs` | `false` | 프로비저너 무관하게 모든 NFS PV 처리 |
| `--sync-interval` | `30s` | 쿼타 동기화 주기 |
| `--metrics-addr` | `:9090` | Prometheus 메트릭 엔드포인트 주소 |
| `--enable-ui` | `false` | 통합 웹 UI 대시보드 활성화 |
| `--ui-addr` | `:8080` | 웹 UI 리슨 주소 |
| `--enable-audit` | `false` | 감사 로깅 활성화 |
| `--audit-log-path` | `/var/log/nfs-quota-agent/audit.log` | 감사 로그 파일 경로 |
| `--state-dir` | `/var/lib/nfs-quota-agent` | 크래시 복구용 `/etc/projects` 및 `/etc/projid` 백업을 위한 호스트 백엔드 디렉토리 (비어있으면 백업 비활성화) |
| `--enable-auto-cleanup` | `false` | 고아 디렉토리 자동 정리 활성화 |
| `--cleanup-interval` | `1h` | 정리 실행 주기 |
| `--orphan-grace-period` | `24h` | 삭제 전 유예 기간 |
| `--cleanup-dry-run` | `true` | 드라이런 모드 (실제 삭제 안함) |
| `--enable-history` | `false` | 사용량 히스토리 수집 활성화 |
| `--history-path` | `/var/lib/nfs-quota-agent/history.json` | 히스토리 저장 경로 |
| `--history-interval` | `5m` | 히스토리 스냅샷 주기 |
| `--history-retention` | `720h` | 히스토리 보관 기간 (30일) |
| `--enable-policy` | `false` | 웹 UI의 자문(advisory)용 네임스페이스 쿼터 정책/위반 조회 활성화 (정보 제공용, 실제 쿼터 크기에는 영향 없음) |
| `--enable-quota-policy` | `false` | QuotaPolicy (`quota.nfs.io/v1alpha1`) 커스텀 리소스 기반 쿼터 강제 적용 활성화 |
| `--quota-policy-single-writer` | `false` | 클러스터 내 유일한 QuotaPolicy 활성화 에이전트로 선언하여 상태 쓰기 저장(status write-back) 활성화 ([docs/quotapolicy-design.md](docs/quotapolicy-design.md) 참조) |
| `--enable-events` | `false` | PV별 쿼터 처리 결과를 `events.k8s.io/v1` Kubernetes Event로 발행 (차트의 `events.enabled` RBAC 권한 필요 — [ADR-0002](docs/adr/0002-kubernetes-events-and-retry-metrics.md) 참조) |
| `--ha-active-file` | (비어있음) | 쿼터 강제 적용의 활성 HA 소유자임을 나타내는 경로; 대기(standby) 인스턴스(파일 부재)는 모든 쿼터 수정을 거부함 (비어있으면 HA 비활성화) |

Helm의 선택값 `kubeAPI.qps` / `kubeAPI.burst`는 설정했을 때만 플래그를 전달하며, 미설정 시 바이너리 기본값을 사용합니다. 높은 제한값은 버스트 중 API 부하를 늘립니다. client-go 기본값으로 되돌리려면 `5` / `10`을 설정합니다.

### 매핑 캐시와 XFS 적용 후 확인

파싱한 `/etc/projects`와 `/etc/projid` 매핑은 절대 경로와 device/inode/size/mtime-ns/ctime-ns를 키로 캐시합니다. 에이전트가 파일을 쓰면 해당 항목을 무효화합니다. 외부 도구가 이 메타데이터를 모두 유지한 채 파일 내용을 바꾸면 오래된 매핑을 읽을 수 있습니다. 캐시를 우회하려면 에이전트 시작 전에 `NFS_QUOTA_DISABLE_MAPPING_CACHE=1`을 설정합니다.

프로젝트 ID를 아는 XFS 적용 후 확인은 `xfs_quota -x -c "report -p -b -n -L <id> -U <id>" <mount>`로 해당 ID의 hard limit만 읽습니다. 매핑 파일로 경로를 해석하지 않으므로 디렉토리의 프로젝트 할당 자체를 독립적으로 입증하지는 않습니다. 상태 조회와 드리프트 확인에는 전체 보고서를 계속 사용합니다.

### PV 어노테이션

에이전트는 PersistentVolume에 다음 어노테이션을 사용합니다:

| 어노테이션 | 설명 |
|------------|------|
| `nfs.io/project-name` | XFS 쿼타용 커스텀 프로젝트 이름 (미설정 시 자동 생성). `Project`, `#`로 시작, `-`로 시작하는 이름은 `repquota -P` 헤더/ID 행과 충돌하므로 검증 단계에서 거부됨 |
| `nfs.io/quota-status` | `applied`: 리밋을 설정하고 다시 읽어 확인했으며, 마지막 확인 시점에 강제되고 있었음. `failed`: 마지막 시도가 실패했거나, 리밋이 강제되지 않거나, 에이전트가 시작된 뒤 쿼타를 설정한 디렉토리가 사라짐. 없음: 처리되지 않음 |
| `nfs.io/quota-status-reason` | `failed`일 때만 설정되는 고정된 원인 값(예: `LimitsNotEnforced`, `UnsafeShrinkRejected`). [연동 계약](docs/integration-contract.md#reasons-for-failed)(영문) 참고 |

### 네임스페이스 쿼터 정책

정책 기능 활성화 시, 에이전트는 다음 우선순위로 Kubernetes 네이티브 리소스에서 쿼터 제한을 읽습니다:

**우선순위: LimitRange > Namespace Annotation > Global Default**

#### 1. LimitRange (권장)

```yaml
apiVersion: v1
kind: LimitRange
metadata:
  name: storage-limits
  namespace: team-a
spec:
  limits:
  - type: PersistentVolumeClaim
    max:
      storage: 50Gi      # 개별 PVC 최대 크기
    min:
      storage: 1Gi       # 개별 PVC 최소 크기
    default:
      storage: 5Gi       # 기본 PVC 크기
    defaultRequest:
      storage: 1Gi       # 기본 요청 크기
```

#### 2. ResourceQuota (네임스페이스 전체)

```yaml
apiVersion: v1
kind: ResourceQuota
metadata:
  name: storage-quota
  namespace: team-a
spec:
  hard:
    requests.storage: 100Gi       # 네임스페이스 전체 스토리지 제한
    persistentvolumeclaims: 10    # 최대 PVC 개수
```

#### 3. 네임스페이스 어노테이션 (폴백)

LimitRange가 없는 경우 네임스페이스 어노테이션을 사용합니다:

| 어노테이션 | 설명 |
|------------|------|
| `nfs.io/default-quota` | 이 네임스페이스 PVC의 기본 쿼터 (예: `10Gi`) |
| `nfs.io/max-quota` | 이 네임스페이스 PVC의 최대 허용 쿼터 (예: `100Gi`) |

## 동작 원리

1. **파일시스템 감지**: 시작 시 파일시스템 타입(XFS 또는 ext4) 자동 감지

2. **PV 감지**: 다음 조건의 NFS PersistentVolume 감시:
   - `Bound` 상태
   - 설정된 프로비저너에 의해 프로비저닝됨 (`--process-all-nfs` 설정 시 모든 NFS PV)
   - **네이티브 NFS PV** (`pv.Spec.NFS`)와 **CSI 기반 NFS PV** (`nfs.csi.k8s.io` 드라이버) 모두 지원

3. **경로 매핑**: NFS 서버 경로를 로컬 경로로 변환:
   - **네이티브 NFS**: `pv.Spec.NFS.Path` 사용
   - **CSI NFS**: `pv.Spec.CSI.VolumeAttributes["share"]` + `["subdir"]` 사용
   - 예시: `/data/namespace-pvc-xxx` → `/export/namespace-pvc-xxx`

4. **프로젝트 ID 생성**: FNV 해시를 사용하여 PV 이름에서 고유한 프로젝트 ID 생성

5. **쿼타 적용**:
   - **XFS**: `xfs_quota`를 사용하여 프로젝트 초기화 및 블록 제한 설정
   - **ext4**: `chattr`로 프로젝트 속성 설정, `setquota`로 제한 설정
   - `projects`와 `projid` 파일에 프로젝트 항목 생성

6. **상태 추적**: 쿼타 상태를 반영하여 PV 어노테이션 업데이트

## NFS 서버 노드에서 실행해야 하는 이유

에이전트는 **반드시** NFS 서버 노드에서 실행해야 합니다. 선택 사항이 아닙니다.

### 이유

```
┌─────────────────────────────────────────────────────────────┐
│                     NFS 서버 노드                            │
│  ┌────────────────────────────────────────────────────────┐ │
│  │              nfs-quota-agent (Pod)                     │ │
│  │                                                        │ │
│  │   xfs_quota / setquota 명령어                          │ │
│  │              ↓                                         │ │
│  │   hostPath: /data  →  container: /export               │ │
│  └────────────────────────────────────────────────────────┘ │
│                          ↓                                  │
│  ┌────────────────────────────────────────────────────────┐ │
│  │          XFS/ext4 파일시스템 (/data)                    │ │
│  │   프로젝트 쿼타는 로컬 파일시스템에서만 설정 가능          │ │
│  └────────────────────────────────────────────────────────┘ │
└─────────────────────────────────────────────────────────────┘
```

| 제약 사항 | 설명 |
|-----------|------|
| **쿼타 명령은 로컬 전용** | `xfs_quota`와 `setquota`는 로컬 파일시스템에서만 동작 |
| **NFS 클라이언트에서 쿼타 설정 불가** | NFS 마운트를 통해서는 쿼타 명령이 작동하지 않음 |
| **직접 파일시스템 접근 필요** | 에이전트는 실제 디스크에 대한 hostPath 접근 필요 |

### 설정 (클러스터 내 NFS 서버)

NFS 서버가 Kubernetes 노드인 경우:

```yaml
# NFS 서버 노드에 레이블 추가
kubectl label node <nfs-server-node> nfs-server=true

# DaemonSet은 nodeSelector 사용
nodeSelector:
  nfs-server: "true"

# 볼륨은 실제 파일시스템을 마운트
volumes:
  - name: nfs-export
    hostPath:
      path: /data  # 서버의 실제 NFS export 디렉토리
```

### 필수 볼륨 마운트

에이전트가 쿼타 명령을 올바르게 실행하려면 특정 볼륨 마운트와 호스트 접근이 필요합니다:

| 볼륨/설정 | 경로 | 타입 | 설명 |
|-----------|------|------|------|
| `hostPID` | - | `false` (차트 기본값) | 필요 없음: 에이전트는 호스트 프로세스를 조회하지 않습니다. 차트의 `hostPID` 값은 꼭 필요한 배포를 위한 opt-in으로만 남아 있습니다 |
| `nfs-export` | 호스트 NFS 경로 | Directory | 실제 NFS export 디렉토리 |
| `dev` | `/dev` | Directory | 쿼타 명령을 위한 블록 디바이스 접근 |
| `etc-projects` | `/etc/projects` | FileOrCreate | 프로젝트 ID와 경로 매핑 파일 |
| `etc-projid` | `/etc/projid` | FileOrCreate | 프로젝트 이름과 ID 매핑 파일 |

Helm 차트는 이러한 마운트를 자동으로 구성합니다. 수동 배포 시:

```yaml
spec:
  containers:
    - name: nfs-quota-agent
      volumeMounts:
        - name: nfs-export
          mountPath: /export
        - name: dev
          mountPath: /dev
        - name: etc-projects
          mountPath: /etc/projects
        - name: etc-projid
          mountPath: /etc/projid
  volumes:
    - name: nfs-export
      hostPath:
        path: /data  # NFS export 경로
        type: Directory
    - name: dev
      hostPath:
        path: /dev
        type: Directory
    - name: etc-projects
      hostPath:
        path: /etc/projects
        type: FileOrCreate
    - name: etc-projid
      hostPath:
        path: /etc/projid
        type: FileOrCreate
```

**참고:** `/etc/projects`와 `/etc/projid` 파일은 XFS 및 ext4 프로젝트 쿼타 시스템에서 프로젝트 ID와 관련 경로를 추적하는 데 사용됩니다.

### 외부 NFS 서버 (클러스터 외부)

NFS 서버가 Kubernetes 클러스터의 일부가 **아닌** 경우 (예: NAS 어플라이언스, 외부 VM):

#### 옵션 1: NFS 서버에서 직접 에이전트 실행 (권장)

```bash
# NFS 서버에서 (Kubernetes 외부)

# 바이너리 다운로드 및 실행
./nfs-quota-agent \
  --kubeconfig=/path/to/kubeconfig \
  --nfs-base-path=/data \
  --nfs-server-path=/data \
  --sync-interval=30s

# 또는 systemd 서비스로 실행
cat <<EOF | sudo tee /etc/systemd/system/nfs-quota-agent.service
[Unit]
Description=NFS Quota Agent
After=network.target

[Service]
Type=simple
ExecStart=/usr/local/bin/nfs-quota-agent \
  --kubeconfig=/etc/kubernetes/admin.conf \
  --nfs-base-path=/data \
  --nfs-server-path=/data
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
EOF

sudo systemctl enable --now nfs-quota-agent
```

#### 옵션 2: NFS 서버에서 Docker 컨테이너로 실행

```bash
# NFS 서버에서
docker run -d \
  --name nfs-quota-agent \
  --privileged \
  -v /data:/export \
  -v /path/to/kubeconfig:/kubeconfig:ro \
  nfs-quota-agent:latest \
  --kubeconfig=/kubeconfig \
  --nfs-base-path=/export \
  --nfs-server-path=/data
```

#### 옵션 3: NFS 서버를 클러스터에 추가

NFS 서버를 Kubernetes 노드(워커)로 추가한 후 `nodeSelector` 사용.

```bash
# NFS 서버에서 - 클러스터 조인
kubeadm join <control-plane>:6443 --token <token> ...

# 노드에 레이블 추가
kubectl label node <nfs-server> nfs-server=true
```

## 아키텍처

```mermaid
flowchart LR
    K["Kubernetes PV 상태"] --> A["Quota Agent"]
    A --> R["경로 및 정책 해석기"]
    R --> Q["Quota 엔진"]
    Q --> F["NFS 백킹 파일시스템"]
    A --> K
```

실제 강제 적용 지점은 NFS 클라이언트 마운트가 아니라 서버의 백킹 파일시스템입니다.
서브시스템 책임, 정책 경계, reconciliation 및 전체 PV-to-quota 순서는
[아키텍처 가이드](docs/architecture.md)를 참고하십시오. 쿼타 상태를 읽어 쓰는 플랫폼은
[연동 계약](docs/integration-contract.md)(영문)을 따르십시오.

## CLI 명령어

에이전트는 여러 관리 명령어를 제공합니다:

```bash
# 쿼타 적용 에이전트 실행 (기본)
nfs-quota-agent run --nfs-base-path=/export --provisioner-name=nfs.csi.k8s.io

# 쿼타 상태 및 디스크 사용량 조회
nfs-quota-agent status --path=/data

# 사용량 상위 디렉토리 조회
nfs-quota-agent top --path=/data -n 10

# 실시간 모니터링 (5초마다 갱신)
nfs-quota-agent top --path=/data --watch

# 다양한 형식의 리포트 생성
nfs-quota-agent report --path=/data --format=json
nfs-quota-agent report --path=/data --format=yaml --output=report.yaml
nfs-quota-agent report --path=/data --format=csv --output=quotas.csv

# 고아 쿼타 정리 (기본: dry-run)
nfs-quota-agent cleanup --path=/data --kubeconfig=~/.kube/config

# 실제 삭제 실행
nfs-quota-agent cleanup --path=/data --kubeconfig=~/.kube/config --dry-run=false

# 확인 없이 강제 삭제
nfs-quota-agent cleanup --path=/data --kubeconfig=~/.kube/config --dry-run=false --force

# 웹 UI 대시보드 실행
nfs-quota-agent ui --path=/data --addr=:8080
```

### 웹 UI 대시보드

시각적 모니터링을 위한 웹 UI 실행:

```bash
nfs-quota-agent ui --path=/data --addr=:8080
```

브라우저에서 http://localhost:8080 접속

![대시보드 스크린샷](docs/screenshots/01-dashboard-quotas.png)

기능:
- 실시간 디스크 사용량 개요 (시각적 프로그레스 바)
- PV/PVC 바인딩 상태 표시
- 확장 가능한 파일 브라우저 (행 클릭 시 디렉토리 내용 조회)
- 고아 디렉토리 관리 및 즉시 삭제
- 사용량 추이 및 히스토리 추적
- 네임스페이스 쿼터 정책 표시
- 감사 로그 뷰어
- 검색, 필터, 정렬 가능한 테이블
- 10초마다 자동 갱신

### 출력 예시

**status 명령어:**
```
NFS Quota Status
================

Path:       /data
Filesystem: xfs
Total:      1.0 TiB
Used:       650.5 GiB (63.5%)
Available:  373.5 GiB

Directory Quotas (45 total)
--------------------------------------------------------------------------------
DIRECTORY                  USED      QUOTA     USED%   STATUS
default-pvc-abc123         8.5 GiB   10 GiB    85.0%   OK
prod-data-xyz789           9.8 GiB   10 GiB    98.0%   WARNING
dev-logs-def456            5.2 GiB   5 GiB     104.0%  EXCEEDED
...
```

**cleanup 명령어:**
```
NFS Quota Cleanup
=================

Path: /data
Mode: DRY-RUN (no changes)

Found 25 NFS PersistentVolumes in cluster

Found 3 orphaned quotas:

PROJECT_ID   PROJECT_NAME              PATH                                     STATUS
------------------------------------------------------------------------------------------
1234567890   pv_old_namespace_pvc_xxx  /data/old-namespace-pvc-xxx              dir missing
2345678901   pv_deleted_app_data       /data/deleted-app-data                   dir exists (2.5 GiB)
3456789012   pv_test_volume            /data/test-volume                        dir missing

Dry-run mode: No changes made.
Run with --dry-run=false to remove orphaned quotas.
```

**top 명령어:**
```
NFS Quota Top - 15:04:05
Path: /data | Total: 1.0 TiB | Used: 650.5 GiB (63.5%) | Free: 373.5 GiB

#   DIRECTORY              USED      QUOTA     USED%   BAR
1   prod-data-xyz789       9.8 GiB   10 GiB    98.0%   [██████████████████░░]!
2   default-pvc-abc123     8.5 GiB   10 GiB    85.0%   [█████████████████░░░]
3   dev-logs-def456        5.2 GiB   5 GiB     104.0%  [████████████████████]!
```

### Prometheus 메트릭

에이전트는 `:9090/metrics`에서 메트릭을 제공합니다:

```
# 디스크 메트릭
nfs_disk_total_bytes{path="/data"} 1099511627776
nfs_disk_used_bytes{path="/data"} 698488954880
nfs_disk_available_bytes{path="/data"} 401022672896

# 디렉토리별 쿼타 메트릭
nfs_quota_used_bytes{directory="prod-data-xyz789"} 10523566080
nfs_quota_limit_bytes{directory="prod-data-xyz789"} 10737418240
nfs_quota_used_percent{directory="prod-data-xyz789"} 98.01

# 요약 메트릭
nfs_quota_directories_total 45
nfs_quota_warning_count 3
nfs_quota_exceeded_count 1
```

`nfs_quota_agent_reconcile_phase_duration_seconds{phase}`는 1ms–5s 버킷(+Inf 포함), `_sum`, `_count`를 제공하는 히스토그램입니다. 고정 phase는 `lock_wait`(전역 뮤텍스 대기), `apply`(프로젝트 파일 쓰기/fsync와 쿼터 명령), `verify`(read-back 명령), `status_update`(클라이언트 제한 대기를 포함한 PV 어노테이션 GET/UPDATE와 기존 오류 처리), `other`(감사 로그·이벤트 큐 등록 등 잠금 안의 나머지 작업)입니다. 성공·실패한 watch reconcile마다 모든 phase를 한 번 기록하며, 캐시 적중 등으로 생략한 phase는 0입니다. HA 대기와 전체 동기화는 제외합니다. 큐가 등록 시각을 저장하지 않아 큐 대기 시간은 제공하지 않습니다. 비동기 Event 전송과 잠금 획득 전 작업도 제외합니다. 이 히스토그램은 scrape마다 갱신되며 다른 메트릭의 30초 캐시는 유지됩니다.

Prebound E2E phase 2는 히스토그램 차이를 `phase_seconds_total`, `phase_seconds_mean`, `phase_time_share`, `reconciles_counted`로 보고합니다. 비율의 분모는 버스트 경과 시간이 아닌 phase 시간의 합입니다. 해당 scrape 구간의 다른 PV·재시도·캐시 적중도 포함합니다. scrape/시계열 누락이나 카운터 초기화는 null로 보고하며 단계 실패로 처리하지 않습니다.

## 사용 예시

### csi-driver-nfs 사용 (권장)

[csi-driver-nfs](https://github.com/kubernetes-csi/csi-driver-nfs)는 Kubernetes에서 권장하는 NFS 프로비저너입니다. CSI 표준을 따르며 VolumeSnapshot을 지원합니다.

```bash
# csi-driver-nfs용 에이전트 설정
helm install nfs-quota-agent ./charts/nfs-quota-agent \
  --namespace nfs-quota-agent \
  --create-namespace \
  --set config.provisionerName=nfs.csi.k8s.io
```

```yaml
# csi-driver-nfs용 StorageClass
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: nfs-csi
provisioner: nfs.csi.k8s.io
parameters:
  server: nfs-server.example.com
  share: /data
reclaimPolicy: Delete
volumeBindingMode: Immediate
mountOptions:
  - nfsvers=4.1
  - hard                    # 실패 시 무한 재시도 (데이터 안정성)
  - noatime                 # 접근 시간 업데이트 비활성화 (성능 향상)
  - rsize=1048576           # 읽기 블록 크기 1MB (성능 향상)
  - wsize=1048576           # 쓰기 블록 크기 1MB (성능 향상)
---
# csi-driver-nfs StorageClass를 사용하는 PVC
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-data
spec:
  accessModes:
    - ReadWriteMany
  storageClassName: nfs-csi
  resources:
    requests:
      storage: 10Gi  # 10Gi로 쿼타 적용
```

#### 네임스페이스/PVC 이름 디렉토리 패턴

에이전트는 네임스페이스와 PVC 이름을 사용한 중첩 디렉토리 구조를 지원합니다. 네임스페이스별로 PV 디렉토리를 구성할 때 유용합니다:

```yaml
# 네임스페이스/pvc-name 하위 디렉토리 패턴 StorageClass
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: nfs-csi-organized
provisioner: nfs.csi.k8s.io
parameters:
  server: nfs-server.example.com
  share: /data
  # 다음과 같은 디렉토리 생성: /data/default/my-pvc, /data/production/app-data
  subDir: ${pvc.metadata.namespace}/${pvc.metadata.name}
reclaimPolicy: Delete
volumeBindingMode: Immediate
mountOptions:
  - nfsvers=4.1
  - hard
  - noatime
  - rsize=1048576
  - wsize=1048576
```

이 패턴 사용 시:
- `default` 네임스페이스의 PVC `my-pvc` → `/data/default/my-pvc`
- `production` 네임스페이스의 PVC `app-data` → `/data/production/app-data`

에이전트는 경로 변환을 자동으로 처리합니다:
- NFS 서버 경로: `/data/default/my-pvc`
- 로컬 마운트 경로: `/export/default/my-pvc` (`nfsBasePath=/export` 설정 시)

#### 권장 마운트 옵션

| 옵션 | 설명 |
|------|------|
| `nfsvers=4.1` | NFS v4.1 프로토콜 사용 (안정성 및 기능 권장) |
| `hard` | 실패 시 NFS 요청 무한 재시도 (데이터 안정성 보장) |
| `noatime` | 접근 시간 업데이트 비활성화 (성능 향상) |
| `rsize=1048576` | 읽기 블록 크기 1MB (대용량 파일 처리량 향상) |
| `wsize=1048576` | 쓰기 블록 크기 1MB (대용량 파일 처리량 향상) |

**선택적 옵션:**

| 옵션 | 설명 |
|------|------|
| `soft` | 재시도 후 오류 반환 (빠른 실패 원할 시 `hard` 대신 사용) |
| `timeo=600` | 타임아웃 (1/10초 단위, 60초) |
| `retrans=2` | 오류 반환 전 재시도 횟수 (`soft` 사용 시) |
| `nolock` | NFS 잠금 비활성화 (레거시 애플리케이션용) |

### nfs-subdir-external-provisioner 사용 (레거시)

```yaml
# nfs-subdir-external-provisioner StorageClass를 사용하는 PVC
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-data
spec:
  accessModes:
    - ReadWriteMany
  storageClassName: nfs-client
  resources:
    requests:
      storage: 10Gi  # 10Gi로 쿼타 적용
```

### 정적 NFS PV 사용

수동 생성 NFS PV를 처리하려면 `--process-all-nfs` 플래그 활성화:

```yaml
# 정적 NFS PV
apiVersion: v1
kind: PersistentVolume
metadata:
  name: my-nfs-pv
spec:
  capacity:
    storage: 50Gi  # 50Gi로 쿼타 적용
  accessModes:
    - ReadWriteMany
  nfs:
    server: nfs-server.example.com
    path: /data/my-volume
```

### QuotaPolicy (선언적 filesystem quota policy)

`QuotaPolicy`(`quota.nfs.io/v1alpha1`)는 각 PVC가 요청한 용량에만 의존하지 않고, filesystem quota 한도를 Kubernetes 오브젝트로 선언할 수 있게 해줍니다. 위 PV/PVC 흐름 위에 얹히는 enforcement policy이지 `ResourceQuota`나 `LimitRange`를 대체하지 않습니다 — 전체 설계와 우선순위 규칙은 [`docs/quotapolicy-design.md`](docs/quotapolicy-design.md)를 참고하세요.

기본값은 off이며, 명시적으로 활성화해야 하고, 노드가 여러 대라면 status write-back을 담당할 노드를 정확히 하나만 지정해야 합니다:

```bash
helm install nfs-quota-agent ./charts/nfs-quota-agent \
  --namespace nfs-quota-agent \
  --create-namespace \
  --set quotaPolicy.enabled=true \
  --set quotaPolicy.singleWriter=true   # NFS 서버 노드 1대에서만 이 release를 운영할 때만
```

```yaml
# 네임스페이스 전역 기본값 + 하드 최대치: "team-a"의 모든 PVC는 요청한
# 용량을 그대로 쓰되 20Gi를 절대 넘을 수 없습니다
# (enforceMax: true는 maxQuota를 advisory가 아닌 hard cap으로 만듭니다).
# defaultQuota(5Gi)는 요청 용량이 0 이하일 때만 쓰이며, 바인딩된 PV에서는 드뭅니다.
apiVersion: quota.nfs.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: team-a-default
  namespace: team-a
spec:
  selector: {}              # 빈 selector = 이 네임스페이스의 모든 PVC
  priority: 100
  defaultQuota: 5Gi
  maxQuota: 20Gi
  enforceMax: true
---
# 위 네임스페이스 전역 정책을 특정 PVC 하나에 대해 override
# (pvcName이 가장 구체적인 selector 종류이므로 priority 값과 무관하게
# team-a-default보다 우선합니다).
apiVersion: quota.nfs.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: team-a-database-override
  namespace: team-a
spec:
  selector:
    pvcName: database-data
  priority: 10
  minQuota: 50Gi
  maxQuota: 200Gi
  enforceMax: true
---
# Label selector 정책: 이 네임스페이스에서 tier=cache 라벨이 붙은 모든 PVC
apiVersion: quota.nfs.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: team-a-cache-tier
  namespace: team-a
spec:
  selector:
    labelSelector:
      matchLabels:
        tier: cache
  priority: 50
  maxQuota: 10Gi
  enforceMax: true
```

컨트롤러가 실제로 해석한 결과 확인:

```bash
kubectl get quotapolicy -n team-a
kubectl get quotapolicy team-a-default -n team-a -o yaml   # status.conditions, .status.failingClaims, .status.driftedClaims
```

`status.conditions`는 `Ready`, `Applied`, `Degraded`, `Drifted`, `LimitRangeConflict`를 보고합니다 — 각각의 의미와 고정된 `reason` 어휘는 `docs/quotapolicy-design.md` §5를 참고하세요.

### 쿼타 상태 확인

```bash
# PV 어노테이션 확인
kubectl get pv <pv-name> -o jsonpath='{.metadata.annotations.nfs\.io/quota-status}'

# NFS 서버에서 쿼타 확인 (XFS)
xfs_quota -x -c "report -p -h" /data

# NFS 서버에서 쿼타 확인 (ext4)
repquota -P -s /data
```

### 쿼타 초과 시 에러

Pod가 스토리지 쿼타를 초과하면 파일시스템 레벨에서 다음과 같은 에러가 발생합니다:

**XFS:**
```bash
$ dd if=/dev/zero of=/data/testfile bs=1M count=2000
dd: error writing '/data/testfile': No space left on device
```

**ext4:**
```bash
$ dd if=/dev/zero of=/data/testfile bs=1M count=2000
dd: error writing '/data/testfile': Disk quota exceeded
```

**애플리케이션 로그:**
```
Error: write /data/output.log: disk quota exceeded
```

| 상황 | errno | 메시지 |
|------|-------|--------|
| 블록 쿼타 초과 | `EDQUOT` (122) | Disk quota exceeded |
| 공간 없음 (XFS) | `ENOSPC` (28) | No space left on device |

**쿼타 적용 테스트:**
```bash
# Pod 내에서 (10Gi PVC 가정)
kubectl exec -it my-pod -- dd if=/dev/zero of=/data/test bs=1M count=15000
# 약 10GB 쓰기 후 에러 발생
```

## 개발

### 빌드

```bash
# 바이너리 빌드
make build

# Linux용 빌드 (여러 아키텍처)
make build-linux

# 검증 기본 검사 실행
make verify

# 컨트롤러 파이프라인 벤치마크 (쿼터 명령은 스텁)
make bench

# 테스트 실행
make test

# 커버리지 포함 테스트
make test-coverage

# 코드 포맷팅
make fmt

# go vet 실행
make vet

# 린터 실행 (golangci-lint 필요)
make lint
```

### 로컬 테스트

```bash
# kubeconfig로 로컬 실행
./bin/nfs-quota-agent \
  --kubeconfig=$HOME/.kube/config \
  --nfs-base-path=/mnt/nfs \
  --nfs-server-path=/data \
  --sync-interval=10s
```

## 문제 해결

### 쿼타가 적용되지 않는 경우

1. 파일시스템 타입과 쿼타 상태 확인:
   ```bash
   # XFS의 경우
   xfs_quota -x -c "state" /data

   # ext4의 경우
   quotaon -p /data
   tune2fs -l /dev/sdb1 | grep -i project
   ```

2. 에이전트 로그 확인:
   ```bash
   kubectl logs -n nfs-quota-agent -l app.kubernetes.io/name=nfs-quota-agent
   ```

3. PV 어노테이션에서 오류 확인:
   ```bash
   kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}: {.metadata.annotations.nfs\.io/quota-status}{"\n"}{end}'
   ```

### 권한 거부 오류

에이전트는 쿼타 명령 실행을 위해 privileged 접근이 필요합니다:
- 컨테이너에 `privileged: true` 보안 컨텍스트 설정
- NFS export 디렉토리가 올바르게 마운트되었는지 확인

### ext4 관련 이슈

1. 프로젝트 쿼타 기능 활성화 확인:
   ```bash
   tune2fs -l /dev/sdb1 | grep "Filesystem features"
   # project가 포함되어야 함
   ```

2. 리밋이 강제되는지 확인 (마운트 옵션은 실제와 다를 수 있음):
   ```bash
   xfs_quota -x -f -c 'state -p' /data
   ```

3. e2fsprogs 버전 확인 (1.43+ 필요):
   ```bash
   tune2fs -V
   ```

## 라이선스

Apache License, Version 2.0 하에 라이선스됩니다. 자세한 내용은 [LICENSE](LICENSE)와 [NOTICE](NOTICE)를 참조하세요. 서드파티 Go 모듈 라이선스 목록은 [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md)에 있으며 `make license`로 재생성합니다. SBOM 생성: `make sbom`.

## 기여

기여를 환영합니다! 이슈와 풀 리퀘스트를 자유롭게 제출해 주세요.
