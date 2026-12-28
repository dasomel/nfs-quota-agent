# 문제 해결

[English](troubleshooting.md) | 한국어

PV에 표시된 원인에서 실제 원인, 확인 명령, 해결 방법까지 안내합니다. 상태와 원인의 규범 표는 [통합 계약](integration-contract.md#reasons-for-failed)에 있습니다. "확인 방법"의 명령은 모두 읽기 전용이며, "해결 방법"의 절차는 클러스터나 호스트를 바꿀 수 있습니다.

## 시작하기

먼저 `nfs-quota-agent doctor`를 실행하십시오. 호스트와 설정을 읽기 전용으로 점검하고 해결 방법을 알려 줍니다([실행 방법](../README-ko.md#호스트-점검)).

아래 값을 한 번 설정합니다. 네임스페이스와 파드 이름은 Helm 릴리스 이름이 `nfs-quota-agent`인 경우입니다. NFS 서버 노드가 여러 대면 볼륨이 있는 노드의 파드를 고르십시오(`kubectl -n $NS get pod -o wide`).

```bash
NS=nfs-quota-agent
POD=$(kubectl -n $NS get pod -l app.kubernetes.io/name=nfs-quota-agent -o jsonpath='{.items[0].metadata.name}')
PV=<pv-name>   # 클레임의 PV: kubectl get pvc <claim> -n <namespace> -o jsonpath='{.spec.volumeName}'
```

NFS 서버 노드에서 실행하는 명령(호스트 명령)에는 그 노드의 export 디렉토리가 필요합니다. 차트 값 `nfsExport.hostPath`(기본값 `/data`)이며, 릴리스에서 읽을 수 있습니다.

```bash
kubectl -n $NS get daemonset nfs-quota-agent -o jsonpath='{.spec.template.spec.volumes[?(@.name=="nfs-export")].hostPath.path}{"\n"}'
```

```bash
EXPORT=<export-directory-on-the-node>      # 위에서 읽은 차트 값 nfsExport.hostPath
MNT=$(findmnt -no TARGET -T "$EXPORT")     # 그 마운트 지점
DIR=$EXPORT/<directory-of-the-volume>
```

상태와 원인 읽기:

```bash
kubectl get pv $PV -o jsonpath='{.metadata.annotations.nfs\.io/quota-status}{"\t"}{.metadata.annotations.nfs\.io/quota-status-reason}{"\t"}{.metadata.annotations.nfs\.io/enforced-limit-bytes}{"\n"}'
# 모든 PV
kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.nfs\.io/quota-status}{"\t"}{.metadata.annotations.nfs\.io/quota-status-reason}{"\n"}{end}'
# 볼륨의 경로와 유형
kubectl get pv $PV -o jsonpath='{.status.phase}{"\t"}{.spec.nfs.path}{.spec.csi.volumeAttributes}{"\t"}{.spec.capacity.storage}{"\n"}'
# 이 볼륨에 대한 에이전트 로그와 이벤트(이벤트는 events.enabled일 때만)
kubectl -n $NS logs $POD | grep -F "$PV"
kubectl get events -n default --field-selector involvedObject.name=$PV
```

`nfs.io/quota-status`는 `applied`, `failed` 또는 없음입니다. `nfs.io/quota-status-reason`은 `failed`인 동안에만 설정되며, 알 수 없거나 없는 원인은 [`EnforcementFailed`](#enforcementfailed)로 읽습니다. 같은 원인은 다음에서도 보입니다.

| 위치 | 방법 |
|---|---|
| 대시보드(`webUI.enabled`) | `kubectl -n $NS port-forward svc/nfs-quota-agent 8080:8080` 후 `http://localhost:8080`. [웹 UI 가이드](web-ui_ko.md) 참고 |
| 에이전트 파드의 CLI | `kubectl exec -n $NS $POD -- /nfs-quota-agent status --path=/export --nfs-server-path=<config.nfsServerPath> --all`이 `FAILED <reason>`을 표시합니다. `--format=json`을 붙이면 `quotas[].quotaStatusReason` |
| 메트릭 | `nfs_quota_agent_pv_status{status="failed",reason="..."}`: `kubectl -n $NS port-forward pod/$POD 9090:9090` 후 `curl -s http://localhost:9090/metrics \| grep nfs_quota_agent_pv_status` |
| 알림(`metrics.prometheusRule.enabled`) | [`NFSQuotaPVFailed`](#nfsquotapvfailed)의 `reason` 라벨 |
| `QuotaPolicy` 상태(`quotaPolicy.singleWriter`) | `kubectl get quotapolicy -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\t"}{.status.failingClaims}{"\n"}{end}'` |

에이전트는 두 가지 방식으로 스스로 재시도합니다. PV 변경에서 실패한 적용은 최대 30초까지 늘어나는 지연으로 재시도하고(원인에 따라 다르며 각 절 참고), `config.syncInterval`(기본 30초)마다 전체 동기화가 모든 PV를 다시 확인합니다. 적용에 성공하면 상태가 `applied`가 되고 원인은 지워집니다. 어노테이션은 에이전트가 중지되거나 삭제된 뒤에도 남습니다.

## 한도를 읽지 못함

대시보드는 **한도 확인 불가**를, `status` / `top` / `report`는 경고와 함께 `unknown`을 표시하고 `nfs_quota_report_available`이 `0`이 됩니다. "쿼터 없음"이 아닙니다. 디스크의 한도는 적용 중일 수 있지만 에이전트가 볼 수 없는 상태입니다. 그동안 `nfs_quota_warning_count`와 `nfs_quota_exceeded_count`에는 샘플이 없고, 한도를 읽지 못한 볼륨에는 `nfs_quota_limit_bytes`와 `nfs_quota_used_percent`가 없습니다. 따라서 그 볼륨의 `NFSQuotaUsageHigh`와 `NFSQuotaUsageExceeded`는 울리지 않고 **울리던 것은 해제되며**, 기록 규칙 `namespace:nfs_quota_limit_bytes:sum`은 사라지거나 읽은 한도만 합산합니다. 그 볼륨의 사용량은 파일 크기 합계이며 이력 샘플은 저장하지 않습니다(추세 차트는 빈 구간을 선으로 잇습니다).

원인과 확인할 것:

- **보고 명령 실패**: 쿼터 집계가 꺼져 있거나(마운트 옵션 `prjquota`, `btrfs quota enable`), 도구가 없거나 권한이 부족하거나, export를 사용할 수 없습니다.
- **쿼터 도구가 오류를 보고함**(`report_denied`): 도구가 성공으로 종료했지만 한도를 읽지 못했습니다. 쿼터 조회 권한이 없을 때의 `xfs_quota`(`XFS_GETQUOTA: Operation not permitted`)와 `repquota`가 그렇습니다. 예를 들어 호스트에서 일반 사용자로 `status`를 실행한 경우이며, root로 실행하세요. 에이전트와 CLI는 쿼터 도구를 C 로캘(`LC_ALL=C`)로 실행하므로 호스트의 언어 설정은 오류 인식에 영향을 주지 않으며, 도구 메시지는 영어로 나옵니다. `prjquota` 없이 마운트한 XFS export는 오류를 출력하지 않을 수 있으며, 다음 원인에 해당합니다.
- **프로젝트 쿼터가 강제되지 않음**(`not_enforced`, XFS와 ext4): 보고에 프로젝트가 하나도 없고 `xfs_quota -x -f -c 'state -p'`가 강제 꺼짐이거나 프로젝트 쿼터 상태를 출력하지 않습니다. `prjquota` 없이 마운트한 export가 그렇습니다. 쿼터가 강제되지만 아직 프로젝트가 없는 export는 **쿼터 없음**이며, 확인 명령 자체가 실패해도 같습니다. 해결 방법은 [LimitsNotEnforced](#limitsnotenforced)를 보세요.
- **한도가 다른 경로로 기록됨**(`path_mismatch`, XFS와 ext4): 보고에 나온 한도 중 `--path` 아래에 있는 것이 없고, 그중 하나가 `--path` 아래에 같은 이름으로 있는 디렉토리의 것입니다. 에이전트는 자신이 보는 경로(`/export/...`)를 `/etc/projects`에 기록하므로, NFS 서버 노드에서 호스트 경로로 `status`, `top`, `report`를 실행하면 이렇게 됩니다. 에이전트 파드 안에서 실행하거나, 실행하는 곳에 경고가 알려 주는 경로가 있으면 그 경로로 실행하세요. 경로 변환 기능은 없습니다. `--path` 아래의 한도가 하나라도 있으면 보고하지 않으며, `--path` 아래에 같은 이름의 디렉토리가 없는 한도는 세지 않습니다.
- **projects 또는 projid 파일을 읽을 수 없음**: 권한이 잘못되었거나, 파일 자리에 디렉토리나 깨진 마운트가 있습니다. 파일이 없는 것은 해당하지 않으며 아직 프로젝트가 없다는 뜻입니다. projid만 읽을 수 없으면 보고에 프로젝트 ID로 나온 한도는 계속 표시합니다.
- **파일 시스템 미확인 또는 미지원**: 경로가 XFS, ext4, btrfs 마운트가 아니거나 `df -T`가 실패했습니다.

```bash
NS=nfs-quota-agent
POD=$(kubectl get pod -n $NS -l app.kubernetes.io/name=nfs-quota-agent -o name | head -1)
kubectl exec -n $NS $POD -- /nfs-quota-agent status --path=/export --all   # the warning line names the cause
kubectl logs -n $NS $POD | grep 'Quota limits'   # logged when the state changes, with the cause
# on the NFS server node
xfs_quota -x -c 'report -p -b' <export>      # XFS
repquota -P <export>                         # ext4
btrfs qgroup show -re <export>               # btrfs
ls -l /etc/projects /etc/projid
```

보고를 다시 읽을 수 있게 되면 다음 새로고침에서 알림이 저절로 사라집니다. 로그는 사용량 샘플러가 남기며, 샘플러는 메트릭 엔드포인트가 켜져 있을 때 동작합니다.

`metrics.prometheusRule.enabled`이면 차트가 이 상태를 [`NFSQuotaLimitsUnknown`](#nfsquotalimitsunknown)으로 알립니다.

## PV 정보를 읽지 못함

대시보드는 PV 정보를 읽지 못했다고 알립니다. 디렉터리, 사용량, 한도는 현재 값이고, PV, 클레임, 네임스페이스, 적용 상태는 이전 값에 그 시각 **기준**이라고 표시하며, 이전 값이 없으면 **PV 알 수 없음**입니다. `/api/quotas`와 `status --format=json`의 행에는 `pvKnown: false`가 붙고, `status`는 `cannot list PersistentVolumes` 경고를 냅니다. "PV 없음"도 "실패 없음"도 아닙니다. 적용 상태를 알 수 없고, 디렉터리가 없는 실패 볼륨은 응답에 없으며(이미 열려 있던 대시보드는 이전 행을 **기준** 시각과 함께 유지합니다), 고아 탭은 스캔 실패를 알립니다. 이미 보이던 목록은 최신이 아니라고 표시한 채 남고, 다시 불러올 때까지 선택, **선택 삭제**, **일괄 정리**를 사용할 수 없습니다. `scan_failed`로 거부된 삭제는 아무것도 지우지 않았습니다.

원인:

- **RBAC**: ServiceAccount(또는 `--kubeconfig`의 사용자)에 `list persistentvolumes` 권한이 없습니다.
- **API 서버 장애**이거나 파드나 호스트에서 접근할 수 없습니다.
- **시간 초과**: 5초 안에 응답이 없거나(큰 클러스터, 느린 API 서버) 브라우저 요청이 먼저 끝났습니다.

```bash
NS=nfs-quota-agent
kubectl auth can-i list persistentvolumes --as=system:serviceaccount:$NS:nfs-quota-agent
kubectl get --raw=/readyz
time kubectl get pv -o name | wc -l
kubectl -n $NS logs -l app.kubernetes.io/name=nfs-quota-agent --tail=200 | grep -F 'Failed to list PVs'
```

목록 조회가 성공하면 다음 새로 고침에서 저절로 사라집니다(실패는 2초 동안 기억됩니다).

## 정책을 읽지 못함

정책 탭은 정책이나 위반을 불러오지 못했다고 알리고(`/api/policies`, `/api/violations`가 `500`) 이전 행을 최신이 아니라고 표시한 채 유지합니다. "정책 없음"도 "위반 없음"도 아닙니다. 에이전트는 `Failed to get namespace policy for LimitRangeConflict check`를 기록합니다. LimitRange를 읽지 못한 경우 `QuotaPolicy`는 이전 `LimitRangeConflict` 조건을 유지하며, 조건이 없던 경우에는 아직 추가하지 않습니다.

원인:

- **RBAC**: `list limitranges`, `list resourcequotas`, `list`/`get namespaces`, (위반의 경우) `list persistentvolumes` 권한이 없습니다. 차트의 ClusterRole은 모두 부여합니다.
- **API 서버 장애**이거나 접근할 수 없습니다.
- **시간 초과**이거나 요청이 먼저 끝났습니다.

```bash
NS=nfs-quota-agent
SA=system:serviceaccount:$NS:nfs-quota-agent
kubectl auth can-i list limitranges --all-namespaces --as=$SA
kubectl auth can-i list resourcequotas --all-namespaces --as=$SA
kubectl auth can-i get namespaces --as=$SA
kubectl auth can-i list namespaces --as=$SA
kubectl get --raw=/readyz
```

## 상태 원인

각 절은 대시보드가 쓰는 `limitInForce`(`none`, `previous`, `unknown`)를 표시합니다. `previous`는 이전에 설정한 한도가 있었다면 유지된다는 뜻입니다.

- [`LimitsNotEnforced`](#limitsnotenforced)
- [`UnsafeShrinkRejected`](#unsafeshrinkrejected)
- [`EnforcementFailed`](#enforcementfailed)
- [`FilesystemUnavailable`](#filesystemunavailable)
- [`UnsafePath`](#unsafepath)
- [`PathOverlap`](#pathoverlap)
- [`PolicyUnavailable`](#policyunavailable)
- [`ProjectIDExhausted`](#projectidexhausted)
- [`StorageClassBindingPathFallbackRejected`](#storageclassbindingpathfallbackrejected)
- [`HAStandby`](#hastandby)

### LimitsNotEnforced

#### 의미

파일시스템에 쿼터가 없거나, 한도를 받기만 하고 강제하지 않습니다. 이 상태에서는 에이전트가 아무것도 적용하지 않으며 Ready가 아닙니다.

`limitInForce`: `none`

#### 가능한 원인

에이전트의 확인 방식(XFS와 ext4는 `xfs_quota state -p`, btrfs는 `btrfs qgroup show`) 기준:

1. XFS 또는 ext4가 프로젝트 쿼타(`prjquota`) 없이 마운트되어 프로젝트 쿼타 상태가 출력되지 않습니다. `mount -o remount,prjquota`로는 켜지지 않습니다([README](../README-ko.md#프로젝트-쿼타-활성화)).
2. 상태가 `Enforcement: OFF`를 보고합니다.
3. btrfs: 쿼타가 활성화되지 않았습니다.
4. 에이전트가 실행 중인 상태에서 노드의 마운트를 고쳤습니다. 파드는 export의 자체 마운트를 유지합니다([에이전트를 먼저 중지](../README-ko.md#에이전트를-먼저-중지)).
5. 최소 구성 또는 클라우드 커널의 ext4: `quota_tree` / `quota_v2` 모듈이 없어 `prjquota` 마운트가 실패하고 커널 로그에 `ext4_enable_quotas: Failed to enable quota tracking (type=0, err=-3, ino=...)`가 남습니다. 파일시스템은 손상되지 않았습니다(출처: [AGENTS.md](../AGENTS.md), [README](../README-ko.md#ext4-파일시스템)).

#### 확인 방법

```bash
kubectl -n $NS logs $POD | grep -F "limits are not enforced"
# NFS 서버 노드에서
findmnt -T "$EXPORT" -o TARGET,FSTYPE,OPTIONS
sudo xfs_quota -x -f -c 'state -p' "$MNT"   # XFS / ext4: "Project quota state" 아래가 "Enforcement: ON"이어야 함
sudo btrfs qgroup show "$MNT"               # btrfs: 꺼져 있으면 "quotas not enabled"로 실패
sudo dmesg | grep -i quota
```

`state -p` 출력에서 중요한 줄은 `Project quota state on ...` 아래의 `Enforcement: ON`입니다. 그 위의 `Accounting: ON`만으로는 충분하지 않습니다. 에이전트는 ext4에도 이 명령을 씁니다([`enforcement.go`](../internal/quota/enforcement.go)).

커널 모듈 확인은 **ext4 export에만** 해당합니다. XFS나 btrfs 호스트에서 `Module quota_tree not found`가 나와도 문제와 관계없습니다.

```bash
modinfo quota_tree && modinfo quota_v2      # ext4 전용: 둘 다 있어야 함
```

#### 해결 방법

[프로젝트 쿼타 활성화](../README-ko.md#프로젝트-쿼타-활성화)를 따르십시오. 파일시스템을 언마운트해야 하면 먼저 [에이전트를 중지](../README-ko.md#에이전트를-먼저-중지)합니다. ext4: `sudo modprobe -a quota_tree quota_v2`(`-a`는 둘 다 로드합니다. 없으면 `quota_v2`가 모듈 파라미터로 전달됩니다). Ubuntu에서 `modinfo`가 둘 다 찾지 못하면 `linux-modules-extra-$(uname -r)`을 설치합니다(`linux-azure-7.0` 같은 커널은 기본 패키지에 포함). ext4 파일시스템에 기능이 있고 옵션 없이 마운트만 된 경우에는 에이전트를 둔 채 `sudo quotaon -P "$MNT"`를 실행할 수 있습니다. btrfs: `sudo btrfs quota enable "$MNT"`.

#### 재시도와 해제

변경 큐에서는 재시도하지 않습니다. 전체 동기화가 매번 다시 확인하고, 강제가 켜지면 한도를 적용해 `applied`가 됩니다. 나중에 강제가 꺼지면 다음 동기화까지 `applied`가 남을 수 있습니다. 확인 자체가 실패하면 마지막으로 알던 상태를 유지합니다([`NFSQuotaEnforcementUnknown`](#nfsquotaenforcementunknown)).

### UnsafeShrinkRejected

#### 의미

적용하려는 한도가 디렉토리의 현재 데이터보다 작거나 사용량을 읽지 못해, 에이전트가 설정을 거부했습니다.

`limitInForce`: `previous`

#### 가능한 원인

에이전트의 축소 방지 로직 기준:

1. PV 용량 또는 `QuotaPolicy`의 `maxQuota`를 현재 사용량 아래로 낮췄습니다.
2. 에이전트 시작 시 이미 한도보다 많은 데이터가 있었고 아직 한도가 없는 디렉토리입니다. 이런 데이터는 디렉토리를 순회해 측정합니다.
3. 쿼타 리포트가 실패했거나 해당 경로의 행이 없어 현재 사용량을 알 수 없습니다. 에이전트가 적용한 한도라도 매핑 줄이 지워지면 행이 사라집니다(XFS / ext4). 이때는 전체 동기화가 [그 줄을 다시 기록한](#enforcementfailed) 뒤, 커널이 보고하는 사용량으로 요청을 판단합니다.
4. 디렉토리를 측정하지 못했습니다. 순회가 실패했거나 큰 트리가 제한 시간(최대 1분, `syncInterval`이 짧으면 더 짧음) 안에 끝나지 않았습니다.
5. 같은 경로에 남은 데이터보다 작은 크기로 PVC를 다시 만들었습니다(XFS / ext4). 에이전트가 이전 매핑을 넘겨받으려던 경우에는 로그에 `already holds ... more than the ... requested`가 남습니다.
6. 큰 데이터가 발견된 것이 아니라 디렉토리를 **아직 측정하지 않은** 경우입니다. 한도를 적용하기 전에 디렉토리를 측정해야 하는데 이번 전체 동기화의 측정 시간이 소진되면, `applied`였던 PV가 `UnsafeShrinkRejected`가 됩니다. 로그 줄은 `Failed to ensure quota for PV`이며 오류에 `not measured yet: this sync pass's walk time is spent, a later pass measures it`가 들어 있습니다. 이 경우에는 `current usage is unsafe or unknown` 줄이 남지 않습니다. 디렉토리를 측정해 한도에 맞으면 저절로 해소됩니다. 전체 동기화 한 번의 측정은 하나의 시간 예산(최대 1분, `syncInterval`이 짧으면 더 짧음)을 나눠 쓰고 대기 중인 디렉토리는 도착한 순서로 처리하므로, 대기가 많으면 여러 번의 동기화가 걸립니다.
7. 더 작은 크기를 요청했는데, 리포트의 행이 그 디렉토리의 것인지 확인되지 않는 경우입니다(XFS / ext4). 에이전트는 행을 근거로 승인하기 전에 디렉토리의 프로젝트를 커널에 확인하며, 그 값은 projects 파일이 이 경로에 부여한 단 하나의 ID여야 합니다. 예전 projects 파일을 복원했거나(경로가 삭제된 PV의 ID로 적혀 있음), 디렉토리를 지우고 다시 만들었거나(ID 없음), 같은 경로의 줄이 둘 이상이거나, ID를 읽을 수 없으면 그렇지 않습니다. 오류에는 `the quota report row of <디렉토리> is for project ID ... and the directory carries ...`가 들어 있습니다. 이때는 행이 없는 것으로 봅니다. 에이전트가 이 PV에 적용한 한도라면 거부하고, 그 밖에는 2번처럼 디렉토리를 측정합니다.
8. 이 PV의 것이 아닌 한도(에이전트 시작 시 확인했거나, 삭제 또는 `Released`된 PV가 남긴 값)보다 작은 크기를 요청했고 리포트에 그 경로의 행이 없는 경우입니다. 2번처럼 디렉토리를 측정합니다. 다른 `Bound` PV가 그 디렉토리를 쓰면 그 한도는 그 볼륨의 것이므로 측정하지 않으며, 두 PV 중 하나를 삭제하거나 다시 지정할 때까지 거부합니다(에이전트 재시작은 파일시스템에 한도가 남아 있지 않을 때만 한도를 잊습니다). project name이 서로 다른 두 PV는 해당하지 않습니다. 둘째 PV가 매핑에서 실패합니다.
9. 디렉토리에 다른 프로젝트의 ID가 있습니다(XFS / ext4). 크기와 관계없이 적용할 때마다 커널에 확인합니다. 적용하면 트리 전체가 이 볼륨으로 옮겨지므로 먼저 디렉토리를 측정합니다. 오류에는 `the directory ... carries project ID ...`와 함께 요청값보다 많은 데이터가 있다는 것, 측정에 실패했다는 것, 또는 그 디렉토리의 `Bound` PV가 그 프로젝트로 적용되어 있다는 것 중 하나가 적힙니다. 이런 ID는 삭제된 PV가 남겼거나, XFS에서는 태그된 상위 디렉토리에서 상속받은 것입니다.
10. 한 디렉토리의 `Bound` PV 두 개가 같은 `nfs.io/project-name`을 쓰고, 이 PV가 현재 적용된 한도보다 작은 크기를 요청하는데 다른 PV가 더 큰 한도를 주장합니다(XFS / ext4). 두 PV는 한도 하나를 설정하므로 더 큰 요청이 이깁니다. 오류에는 `PV ... on the same directory has the same project name`이 들어 있습니다. 모두 낮추면 새 크기 중 가장 큰 값으로 수렴합니다. 데이터가 어느 한 크기보다 많으면 모두 거부된 채로 남습니다. 큰 쪽을 다른 쪽보다 아래로 낮추거나, 에이전트 재시작 후 큰 쪽의 첫 적용이 실패하면, 한도가 최대 한 번의 동기화 동안 최종값보다 낮을 수 있습니다. 한도는 데이터가 들어갈 때만 설정합니다.
11. 새 PV(에이전트 시작 시 `Bound`가 아니었던 PV), 또는 재시작 뒤 이미 `UnsafeShrinkRejected`였고 한도가 없는 PV의 디렉토리에 요청값보다 많은 데이터가 있습니다. 오류에는 `PV ... has no limit and its directory ... holds ...`가 적히며, 순회가 끝나지 않았으면 `at least`가 붙습니다. 리포트에 이미 사용량이 보이면 `new quota ... is below current usage`가 적힙니다. 순회가 끝나지 않았는데 센 양이 요청값 이하이면 거부하지 않고 한도를 적용하며, 로그에 `Applying a quota without knowing what the directory holds`가 남습니다. 에이전트를 재시작해도 이 거부는 풀리지 않습니다.

XFS와 ext4에는 KiB 단위로 전달하므로 요청값을 내림하고, XFS는 다시 파일시스템 블록 단위로 올림한 뒤 비교합니다.

#### 확인 방법

```bash
kubectl -n $NS logs $POD | grep -F "current usage is unsafe or unknown"
kubectl -n $NS logs $POD | grep -F "not measured yet"
kubectl -n $NS logs $POD | grep -E "already holds .* requested for PV"
kubectl -n $NS logs $POD | grep -F "rowSetAside=\"the "
kubectl get pv $PV -o jsonpath='{.spec.capacity.storage}{"\t"}{.metadata.annotations.nfs\.io/enforced-limit-bytes}{"\n"}'
kubectl exec -n $NS $POD -- /nfs-quota-agent audit --pv=$PV --fails-only   # audit.enabled일 때만
# NFS 서버 노드에서
sudo du -sh "$DIR"
sudo lsattr -pd "$DIR"; grep -F ":$DIR" /etc/projects   # XFS / ext4: 디렉토리의 프로젝트 ID와 파일에 적힌 ID
sudo xfs_quota -x -c 'report -p -b -h' "$MNT"   # XFS
sudo repquota -P -s "$MNT"                      # ext4
sudo btrfs qgroup show -re "$MNT"               # btrfs
```

#### 해결 방법

로그에 `not measured yet`이 있으면 기다리십시오. 그 밖에는 볼륨의 공간을 비우거나 더 큰 용량을 요청하십시오. PV 용량을 늘리거나(StorageClass가 허용하면 PVC 확장, 아니면 관리자가 PV 변경) `QuotaPolicy` 한도를 조정합니다. 사용량을 읽지 못하면 먼저 리포트 명령 문제를 해결합니다(로그에 오류가 있음). [data already in the directory](integration-contract.md#data-already-in-the-directory) 참고.

9번 원인은 공간을 비우거나 디렉토리의 데이터보다 큰 용량으로 올리십시오. 다른 `Bound` PV가 그 ID로 적용되어 있으면 두 PV 중 하나를 삭제하거나 다시 지정하십시오. 트리를 제한 시간 안에 순회하지 못해 측정이 실패하면, `du -s`로 데이터가 맞는지 확인한 뒤 오류에 나온 ID(`not the <ID> of PV <이름>`)를 디렉토리에 지정하십시오. 다음 동기화가 적용합니다.

```bash
# NFS 서버 노드에서
sudo chattr +P -p $ID "$DIR"                             # ext4; 하위 항목은 에이전트가 태그합니다
sudo xfs_quota -x -c "project -s -p $DIR $ID" "$MNT"     # XFS
```

10번 원인은 이 PV를 다른 PV의 크기로 올리거나 다른 PV를 낮추십시오. 둘 다 거부된 채로 남거나 한쪽이 다른 쪽 요청보다 작아야 하면, 두 PV 중 하나를 삭제하거나 다시 지정하십시오. 남은 PV가 요청한 크기를 받습니다. 또는 한쪽에 다른 `nfs.io/project-name`을 주십시오. 다른 쪽은 요청한 크기를 받고, 이름을 바꾼 PV는 매핑 때문에 `failed`(`EnforcementFailed`)로 남습니다.

7번 원인으로 거부된 경우에는 다음 중 하나를 선택합니다.

- **projects 파일 수정**: 이 디렉토리의 줄 가운데 ID가 `lsattr`에 나온 값과 다른 줄을 제거합니다([매핑 파일을 편집하기 전에](#enforcementfailed)). 그러고 나서 볼륨 자신의 줄이 없으면 전체 동기화가 두 번의 동기화 뒤에 다시 기록하고, 커널이 보고하는 사용량으로 요청을 판단합니다. 에이전트가 만들지 않은 두 번째 줄이 같은 경로에 있으면 이 방법으로만 해결됩니다. 디렉토리에 ID가 없는 경우는 이 방법으로 해결되지 않습니다.
- **현재 적용된 한도와 디렉토리의 데이터(`du -s`)보다 모두 큰 용량으로 올리기**: 에이전트가 적용하면서 삭제된 PV의 매핑을 넘겨받고 디렉토리를 다시 태그합니다. 디렉토리에 이 볼륨의 ID가 있거나 ID가 없으면 용량 확장은 데이터와 비교하지 않으므로, 데이터보다 작은 크기도 그대로 설정되어 쓰기가 실패합니다. 그 뒤에 요청한 더 작은 크기는 디렉토리 자신의 행으로 판단합니다.
- **에이전트 재시작**: 먼저 `du -s`로 디렉토리의 데이터가 적용될 크기보다 작은지 확인합니다. 재시작하면 `Bound` PV를 모두 다시 적용합니다. `UnsafeShrinkRejected`였고 한도가 없는 PV는 데이터가 크기를 넘는 것이 확인되지 않을 때만 적용합니다. 더 작은 크기는 디렉토리를 순회해 측정한 값이 한도에 맞을 때만 적용합니다(순회 결과는 커널이 세는 값보다 작을 수 있습니다: 디렉토리 블록, 삭제했지만 열려 있는 파일). 바뀌지 않은 크기는 디렉토리에 이 볼륨의 ID가 있거나 ID가 없으면 데이터를 보지 않고 적용하며 디렉토리를 태그합니다.

에이전트가 실행 중일 때 이전 크기로 되돌리면 아무것도 적용하지 않으므로 태그도 다시 하지 않습니다.

알려진 한계: 확인은 디렉토리 자체의 프로젝트 ID만 읽습니다. 그 아래가 모두 태그되었다는 뜻은 아닙니다. `chattr -R`이나 `project -s`가 중간에 끊기면 일부 파일이 행의 사용량에서 빠질 수 있습니다.

#### 재시도와 해제

재시도합니다. 거부한 디렉토리는 순회 시간에 따라 30초에서 5분이 지난 뒤에 다시 측정하므로, 삭제한 파일은 그만큼 늦게 반영됩니다. 새 PV 객체, 같은 경로의 다른 디렉토리, 직전 측정값을 덮는 더 큰 한도는 더 빨리 측정합니다. 적용에 성공하면 상태가 해제됩니다.

### EnforcementFailed

#### 의미

한도 설정 또는 다시 읽기에 실패했거나, 다른 원인에 해당하지 않는 문제가 발생했습니다. 한도가 적용 중인지는 알 수 없습니다.

`limitInForce`: `unknown`

#### 가능한 원인

PV의 로그 줄에 어느 것인지 나옵니다.

1. `project identity conflict`(XFS / ext4): `/etc/projects` 또는 `/etc/projid`가 경로, 프로젝트 이름, ID를 이미 다른 것에 할당했고 에이전트가 넘겨받지 않았습니다. `(not taking over:` 뒤의 문구가 이유입니다. 해결 방법을 참고하십시오.
2. `project identity conflict` 없는 `failed to add project`: 매핑 파일을 갱신하지 못했습니다.
3. `failed to set quota limit` / `failed to initialize project`(XFS), `failed to set quota limit`(ext4), `failed to set btrfs quota limit`: 쿼타 명령이 실패했습니다.
4. btrfs: `is not a btrfs subvolume`. 볼륨 디렉토리는 subvolume이어야 하고 쿼타가 활성화되어 있어야 합니다.
5. `invalid path` / `invalid projectName`: 경로나 이름에 공백, 작은따옴표 또는 큰따옴표, 제어 문자가 있습니다. XFS와 ext4에서는 프로젝트 이름(`nfs.io/project-name`)에 `:`가 있거나, 정확히 `Project`이거나, `#` 또는 `-`로 시작해도 거부합니다([`validate.go`](../internal/quota/validate.go)).
6. `read-back verification failed`: 명령은 성공했지만 리포트를 읽지 못했거나 행이 없거나 다른 값이 나옵니다. XFS와 ext4는 요청값을 KiB 단위로 내림하고 XFS는 다시 파일시스템 블록 단위로 올림하며, 그것만으로는 불일치가 아닙니다.
7. `check path`: 디렉토리를 검사하지 못했습니다(예: I/O 또는 권한 오류).

NFS 경로나 스토리지 용량이 없는 PV는 로그와 메트릭에만 남고 어노테이션이 붙지 않습니다.

#### 확인 방법

```bash
kubectl -n $NS logs $POD | grep -F "$PV"
kubectl exec -n $NS $POD -- /nfs-quota-agent audit --pv=$PV --fails-only   # audit.enabled일 때만
# NFS 서버 노드에서
ls -ld "$DIR"
sudo cat /etc/projects                       # id:경로 (에이전트가 보는 경로, /export/...)
sudo cat /etc/projid                         # 이름:id, 사용자 지정 이름과 관리자의 항목 포함
sudo xfs_quota -x -c 'report -p -h' "$MNT"   # XFS
sudo repquota -P -s "$MNT"                   # ext4
sudo btrfs subvolume show "$DIR"             # btrfs
sudo btrfs qgroup show -re "$MNT"            # btrfs
```

충돌이면 그 경로나 프로젝트 이름을 쓰는 `Bound` PV도 확인합니다(어노테이션이 없으면 이름은 `pv_`에 PV 이름을 붙이고 `-`를 `_`로 바꾼 뒤 `pv_` 다음 32자까지 자른 것입니다).

```bash
kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.phase}{"\t"}{.spec.nfs.path}{.spec.csi.volumeAttributes}{.spec.local.path}{.spec.hostPath.path}{"\t"}{.metadata.annotations.nfs\.io/project-name}{"\n"}{end}'
```

#### 해결 방법

로그가 가리키는 것을 고칩니다. btrfs: 볼륨을 subvolume으로 만듭니다.

`project identity conflict`는 `(not taking over:` 뒤의 문구에 따라 처리합니다. **누구의 줄인지 확인하기 전에는 매핑 줄을 제거하지 마십시오.** 에이전트가 거부하는 것은 사용 중인 볼륨이나 관리자의 매핑을 보호하기 위해서입니다.

| 로그 문구 | 의미 | 조치 |
|---|---|---|
| `PV <name> still uses the mapping` | `Bound` PV가 그 경로나 프로젝트를 사용 중 | 매핑 파일을 건드리지 마십시오. 두 PV 중 하나를 삭제하거나 다른 경로 또는 프로젝트 이름으로 다시 만듭니다. 한쪽이 마지막 요소만으로 그 디렉토리에 도달한 경우(`config.nfsServerPath` 밖의 경로)에는 그 PV를 삭제하거나 다시 지정합니다 |
| `project "<name>" was not derived by this agent` | 이름이 `pv_`로 시작하지 않음: 사용자 지정 `nfs.io/project-name` 또는 관리자의 프로젝트. 이 검사가 먼저이므로 사용하는 PV가 없다는 뜻은 **아닙니다** | `Bound` PV를 확인합니다(위 명령). 경로나 이름을 쓰는 PV가 있으면 위 행과 같이 처리합니다. 사라진 내 PV의 사용자 지정 이름이었다면 [a path used again by another PV](integration-contract.md#a-path-used-again-by-another-pv)의 두 가지 방법 중 하나를 씁니다. 그 밖에는 관리자의 프로젝트이므로 소유자에게 문의합니다. 에이전트에서 고칠 것은 없습니다 |
| `is not one this agent derives`, `is not inside`, `has more than one path`, `has more than one name`, `has a path and no name`, `is also mapped to id`, `unusable`, `unfinished entry`, `no mapping entry explains` | 에이전트가 쓰는 형식의 줄이 아님 | 그 줄의 소유자에게 문의합니다. 에이전트를 위해 임의로 제거하지 마십시오 |
| `list PVs:`, `is no longer listed as it was on this path` | 이전 볼륨이 사라졌는지 확인하지 못함 | 재시도합니다. 계속되면 API 접근을 확인합니다 |
| `read usage:`, `measure <path>:` | 사용 중인 용량을 알 수 없음 | 표시된 리포트 명령 또는 디렉토리 오류를 해결합니다 |
| `remove project id`, `remove project name` | 매핑 파일 쓰기 실패 | 표시된 오류를 해결합니다 |

디렉토리에 요청값보다 많은 데이터가 있어 넘겨받기를 거부한 경우는 [`UnsafeShrinkRejected`](#unsafeshrinkrejected)로 표시됩니다. 리포트에 디렉토리 자신의 프로젝트 행이 없으면 디렉토리를 순회해 측정하며, 다른 측정과 같은 시간 제한과 대기 규칙을 따릅니다. 이전 매핑에 적힌 다른 경로가 아직 있는데 그 경로 자신의 행이 없는 경우에도 `which the old mapping also names`와 함께 거부합니다. 그 경로의 줄을 손으로 제거하십시오.

**사라진 매핑 줄은 다시 기록됩니다**(XFS와 ext4). `/etc/projects`나 `/etc/projid`에서 줄을 지워도(손으로 지웠거나 예전 사본을 복원한 경우) 커널의 한도와 디렉토리의 프로젝트는 그대로입니다. 다만 리포트, 메트릭, 대시보드에서 볼륨이 보이지 않게 되고 더 작은 크기 요청은 거부됩니다. 주기적인 전체 동기화는 에이전트가 한도를 적용한 볼륨의 `ID:디렉토리` 줄(디렉토리가 다른 프로젝트 ID로만 적힌 경우 포함)이나 그 ID의 이름 줄이 두 번 연속으로 없으면 줄을 다시 기록합니다. 줄이 사라지고 대략 `syncInterval`의 1~2배 뒤입니다. 쿼타 명령은 실행하지 않으므로 노드에서 손으로 올려 둔 한도를 포함해 어떤 한도도 바뀌지 않습니다. 로그에는 `Project mapping lost, wrote its lines back`이 남고, 감사 로그와 Event는 남지 않습니다. 그사이에 요청한 크기는 이어서 평소대로 처리합니다.

다음 경우에는 기록하지 않습니다.

- 다른 줄이 경로나 ID를 다른 것에 할당하고 있는 경우(같은 ID로 손으로 추가한 두 번째 줄 포함). 아무것도 덮어쓰지 않고 PV 상태는 그대로입니다. 한도가 커널에 남아 있기 때문입니다. `Project mapping lost, not writing it back over other lines` 로그 한 줄과 `QuotaDrifted` Warning Event 하나가 남고, 줄이 정상으로 돌아온 뒤 충돌이 다시 생길 때만 또 남습니다. 다음에 한도를 적용할 때 삭제된 PV의 남은 매핑은 평소처럼 넘겨받고, 그 밖의 충돌은 적용을 실패시킵니다. 바로 고치려면 파일을 수정하십시오.
- 디렉토리에 그 프로젝트 ID가 없는 경우(커널에 직접 확인). 지우고 다시 만들었거나(inode 번호가 같아도 해당), 다른 프로젝트로 태그했거나, ID를 읽을 수 없는 경우입니다. 로그에 `the directory is not known to carry the project`가 한 번 남습니다. 디렉토리에 한도가 없을 수 있는데도 상태는 그대로이며, 더 작은 크기는 거부됩니다([`UnsafeShrinkRejected`](#unsafeshrinkrejected) 7번 원인). 에이전트를 재시작하면 한도를 다시 적용합니다. PV를 지우고 다시 만들어도 됩니다. 어느 쪽도 데이터를 확인해 준다고 기대하지 말고, 먼저 `du -s`로 PV 크기보다 작은지 확인하십시오. 파일에 충돌하는 줄이 남아 있으면 먼저 고치십시오.
- 줄이 사라진 뒤 에이전트를 재시작한 경우. `Bound` PV를 모두 다시 적용하므로 사라진 `/etc/projects` 줄은 복구됩니다. `/etc/projid` 줄만 사라졌다면 ID를 더는 알 수 없어, 줄을 손으로 추가할 때까지 PV가 `project identity conflict`(`has a path and no name`)로 실패합니다.
- 대기(standby) 인스턴스는 확인하지 않고, 읽을 수 없는 파일은 횟수에 넣지 않으며, `QuotaPolicy`를 읽을 수 없는 볼륨은 건드리지 않습니다. 다른 프로세스가 잠금을 잡고 있으면 다음 동기화에서 다시 시도합니다.

`Bound` 상태인 PV의 줄은 일부러 지워도 다시 생기므로, 편집하려면 에이전트를 먼저 중지하십시오.

매핑 파일을 편집하기 전에: 에이전트가 파일을 쓸 때 잡는 잠금은 편집기를 막지 못하므로 볼륨 프로비저닝이 없을 때 작업하고, 파드에 단일 파일로 마운트되므로 제자리에서 편집합니다(`sed -i`나 `mv`가 아니라 `cp`로 덮어쓰기). 명령은 [퀵 스타트 테스트 볼륨의 리밋 제거](../README-ko.md#빠른-시작-테스트-볼륨의-리밋-제거)(퀵 스타트의 프로젝트와 `/srv/nfs/k8s`가 적혀 있으니 자신의 프로젝트와 export로 바꿔 쓰십시오), 주의 사항은 [에이전트의 리밋 제거](../README-ko.md#에이전트의-모든-리밋-제거-xfs와-ext4)를 참고하십시오. 삭제된 PV의 남은 매핑은 [`cleanup` 명령](../README-ko.md#cleanup-명령어)(기본이 dry run)으로 확인할 수 있습니다.

#### 재시도와 해제

최대 30초까지 늘어나는 지연으로, 그리고 전체 동기화마다 재시도합니다. 적용과 다시 읽기에 성공하면 해제됩니다.

### FilesystemUnavailable

#### 의미

에이전트가 한도를 설정했던 볼륨의 디렉토리가 없어 적용 중인 한도가 없습니다.

`limitInForce`: `none`

#### 가능한 원인

1. NFS 서버에서 볼륨 디렉토리가 삭제, 이름 변경 또는 이동되었습니다.
2. `quotaPolicy.singleWriter`일 때 `QuotaPolicy` 상태에만 해당: 정책이 매칭한 클레임의 디렉토리가 이 노드에 없습니다.

실행 중인 에이전트가 본 적 없는 디렉토리의 PV는 건너뛰며 상태가 없습니다([상태가 없는 PV](#상태가-없는-pv)).

#### 확인 방법

```bash
kubectl -n $NS logs $POD | grep -F "Directory does not exist"
kubectl exec -n $NS $POD -- ls -ld /export/<directory-of-the-volume>
# NFS 서버 노드에서
ls -ld "$DIR"
findmnt -T "$EXPORT"
```

#### 해결 방법

디렉토리를 복구하거나(btrfs는 subvolume으로), 더 이상 필요 없으면 PV와 PVC를 삭제합니다.

#### 재시도와 해제

전체 동기화마다 다시 확인하며 디렉토리가 생기면 적용합니다. 에이전트를 재시작한 뒤에는 디렉토리가 없는 동안 어노테이션은 `failed`로 남지만 메트릭에는 더 이상 집계되지 않습니다.

### UnsafePath

#### 의미

에이전트가 쿼타를 적용하지 않는 PV 경로입니다. 이 거부로는 한도가 설정되지 않으며 이전 한도는 남습니다. 거부 이유: [보안 모델](security.md#3-threat-model).

`limitInForce`: `previous`

#### 가능한 원인

1. export(`config.nfsBasePath`) 아래의 구성 요소가 심볼릭 링크입니다. 기준 경로 자체는 링크여도 됩니다.
2. 경로가 export 자체입니다.
3. 경로에 `..`이 있습니다.
4. 경로가 디렉토리가 아니라 파일입니다.

#### 확인 방법

```bash
kubectl -n $NS logs $POD | grep -F "PV path refused"
kubectl get pv $PV -o jsonpath='{.spec.nfs.path}{.spec.csi.volumeAttributes}{"\n"}'
# NFS 서버 노드에서: 각 구성 요소를 표시하며 링크는 "l"
namei -l "$DIR"
```

#### 해결 방법

PV가 export 안의 실제 디렉토리를 가리키게 합니다. 링크를 실제 디렉토리로 바꾸거나 올바른 경로의 PV를 만듭니다. 이전에 설정한 한도는 제거할 때까지 남습니다([방법](../README-ko.md#에이전트의-모든-리밋-제거-xfs와-ext4), [btrfs](../README-ko.md#btrfs의-리밋-제거)).

#### 재시도와 해제

변경 큐에서는 재시도하지 않습니다. 전체 동기화가 매번 확인해 경로가 허용되면 적용합니다.

### PathOverlap

#### 의미

볼륨 디렉토리가 다른 볼륨과 겹칩니다. 이 거부로는 한도가 설정되지 않으며, 이전 한도는 남지만 거부되는 동안 크기를 바꿀 수 없습니다. 이유: [보안 모델](security.md#3-threat-model).

`limitInForce`: `previous`

#### 가능한 원인

1. 디렉토리가 다른 Bound PV(삭제 중 포함)의 디렉토리를 포함합니다. 에이전트가 관리하지 않는 PV도 해당합니다. 서버 경로 아래에 있고 이 노드에 존재하는 `hostPath`, `local` PV도 포함됩니다.
2. PV 경로가 `config.nfsServerPath` 아래에 없어 마지막 요소만으로 매칭되고, 그 위치가 다른 PV가 직접 지정한 디렉토리에 걸립니다.

#### 확인 방법

```bash
kubectl -n $NS logs $POD | grep -F "PV path refused"      # 상대 PV와 두 경로가 표시됨
kubectl -n $NS logs $POD | grep -F "does not match server path prefix"
kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.phase}{"\t"}{.spec.nfs.path}{.spec.csi.volumeAttributes}{.spec.local.path}{.spec.hostPath.path}{"\n"}{end}'
```

#### 해결 방법

볼륨마다 다른 볼륨의 상위가 아닌 디렉토리를 주거나 `config.nfsServerPath`를 바로잡습니다. basename 매핑으로 다른 PV가 이미 도달한 디렉토리를 직접 지정한 PV는 XFS / ext4에서 넘겨받지 않으며, basename PV를 삭제하거나 다시 지정할 때까지 `EnforcementFailed`로 남습니다. 자세한 내용: [README](../README-ko.md#pv가-원인-pathoverlap으로-failed인-경우).

#### 재시도와 해제

변경 큐에서는 재시도하지 않습니다. 겹침이 해소된 뒤 다음 전체 동기화에서 적용됩니다.

### PolicyUnavailable

#### 의미

이 볼륨의 크기를 정하는 `QuotaPolicy` 객체나 PVC 라벨을 읽지 못했고, 정책 없이 적용할 값이 현재 한도와 다르거나 현재 한도를 읽지 못해 한도를 그대로 둡니다. `quotaPolicy.enabled`가 필요합니다.

`limitInForce`: `previous` (읽지 못한 경우는 알 수 없음)

#### 가능한 원인

1. 목록 조회 중 일시적인 API 서버 오류.
2. 에이전트의 ServiceAccount가 `quotapolicies` 또는 `persistentvolumeclaims`를 list할 수 없습니다(차트는 `quotaPolicy.enabled`일 때만 부여).
3. XFS / ext4에서 정책을 읽지 못하는 동안, 리포트에 나온 한도(또는 한도 없음)가 그 디렉토리의 것이 아닐 수 있어 아무것도 적용하지 않는 경우입니다. 경고 로그와 오류에 ID가 나오고 어느 쪽이 문제인지 알려 줍니다.
   - 디렉토리에 다른 프로젝트의 ID가 있고 projects 파일은 경로에 이 볼륨의 줄만 부여하거나 아무 줄도 부여하지 않는 경우입니다. 파일을 고치지 마십시오. 디렉토리의 ID로 줄을 추가하면 해가 됩니다. 정책을 다시 읽으면 크기를 평소대로 처리하며, `UnsafeShrinkRejected`로 거부될 수 있습니다.
   - 그 밖에는 projects 파일을 수정해야 합니다. 디렉토리에 프로젝트 ID가 있는데 파일이 경로에 그 ID만 부여하지 않거나, 디렉토리의 ID를 읽을 수 없는데 파일이 경로에 볼륨 자신의 것이 아닌 ID를 부여하는 경우입니다(삭제한 PV가 남긴 줄, 예전 파일 복원). 그 경로의 줄은 이 볼륨의 것 하나만 있어야 합니다. ID를 읽을 수 없는 디렉토리에는 그때까지, 또는 정책을 다시 읽을 때까지 한도가 전혀 없을 수 있습니다.

   디렉토리에 다른 프로젝트의 ID가 있으면, 이 에이전트가 전에 그 PV에 적용한 한도도 복원하지 않습니다.

   프로젝트 ID가 없는 디렉토리는 보류하지 않습니다. PV 용량이나 이 에이전트가 전에 적용한 한도를 평소대로 적용하며, [`UnsafeShrinkRejected`](#unsafeshrinkrejected)로 거부될 수 있습니다.

CRD가 없는 것은 이 원인이 되지 않습니다. 에이전트는 `QuotaPolicy CRD not installed`를 한 번 기록하고 정책이 없는 것처럼 동작하므로 PV 용량이 적용됩니다. 해석할 수 없는 객체는 건너뜁니다(`Failed to convert QuotaPolicy`). `quotaPolicy.enabled=false`이면 에이전트는 이 원인을 설정하지 않습니다.

#### 확인 방법

`can-i` 확인은 `quotaPolicy.enabled`가 true일 때만 의미가 있으며, DaemonSet에는 `--enable-quota-policy`로 나타납니다. 그 줄의 출력이 없으면 기능이 꺼져 있고 차트가 두 권한을 모두 부여하지 않으므로 `no`가 정상입니다.

```bash
kubectl -n $NS logs $POD | grep -E "Cannot read QuotaPolicy|Failed to list PersistentVolumeClaims|governing policy is unknown|QuotaPolicy CRD not installed|Failed to convert QuotaPolicy"
kubectl -n $NS get daemonset nfs-quota-agent -o jsonpath='{.spec.template.spec.containers[0].args}{"\n"}' | grep -F -- --enable-quota-policy
kubectl get crd quotapolicies.quota.nfs.io
kubectl auth can-i list quotapolicies.quota.nfs.io --as=system:serviceaccount:$NS:nfs-quota-agent
kubectl auth can-i list persistentvolumeclaims --all-namespaces --as=system:serviceaccount:$NS:nfs-quota-agent
```

#### 해결 방법

API 접근을 복구하거나, `quotaPolicy.enabled=true`로 릴리스를 업그레이드해 RBAC 권한을 복구합니다.

#### 재시도와 해제

변경 큐에서는 재시도하지 않습니다. 목록 조회에 성공한 다음 전체 동기화에서 정책을 적용하고 상태를 해제합니다.

### ProjectIDExhausted

#### 의미

볼륨의 프로젝트 이름에 쓸 빈 프로젝트 ID를 찾지 못했습니다(XFS / ext4).

`limitInForce`: `previous`

#### 가능한 원인

ID는 이름의 해시에서 만들고 충돌하면 4096번 탐색합니다. 에이전트 코드에 따르면 이것이 소진되는 것은 ID 공간이 가득 찬 것이 아니라 매핑 파일이 손상되었거나 조작되었음을 뜻합니다. 이 원인은 이벤트를 남기지 않습니다.

#### 확인 방법

```bash
kubectl -n $NS logs $POD | grep -E "Project ID collision|no available project ID"
kubectl exec -n $NS $POD -- /nfs-quota-agent audit --action=ALLOCATE --fails-only   # audit.enabled일 때만
# NFS 서버 노드에서
sudo wc -l /etc/projects /etc/projid
sudo sort -t: -k2 /etc/projid | less
```

#### 해결 방법

[에이전트의 리밋 제거](../README-ko.md#에이전트의-모든-리밋-제거-xfs와-ext4)의 주의 사항을 지켜 매핑 파일을 고칩니다. 두 파일의 사본을 두고, 식별하지 못한 줄은 바꾸지 마십시오.

#### 재시도와 해제

늘어나는 지연과 전체 동기화마다 재시도합니다. 빈 ID를 찾아 적용에 성공하면 해제됩니다.

### StorageClassBindingPathFallbackRejected

#### 의미

`storageClassNames`로 제한된 `QuotaPolicy`가 적용되는데 PV 경로가 `config.nfsServerPath` 아래에 없어, 로컬 디렉토리 매핑이 추측이 됩니다.

`limitInForce`: `previous`

#### 가능한 원인

1. `config.nfsServerPath`가 export한 디렉토리의 서버 경로가 아닙니다.
2. PV가 그 디렉토리 밖을 가리킵니다.

#### 확인 방법

```bash
kubectl -n $NS logs $POD | grep -F "path mapping used basename fallback"
kubectl get pv $PV -o jsonpath='{.spec.storageClassName}{"\t"}{.spec.nfs.path}{.spec.csi.volumeAttributes}{"\n"}'
kubectl -n $NS get daemonset nfs-quota-agent -o jsonpath='{.spec.template.spec.containers[0].args}{"\n"}'
kubectl get quotapolicy -A -o yaml | grep -B8 -A4 storageClassNames
```

#### 해결 방법

`config.nfsServerPath`를 export의 서버 경로로 설정하고 릴리스를 업그레이드합니다.

#### 재시도와 해제

늘어나는 지연과 전체 동기화마다 재시도하며, 경로가 직접 매핑되면 해제됩니다.

### HAStandby

#### 의미

이 에이전트 인스턴스는 HA 대기 상태라 아무것도 바꾸지 않았습니다. 대기 인스턴스는 보통 PV 상태를 쓰지 않으며, 이 원인은 `QuotaPolicy` 상태에서 보입니다. PV에 남는 경우는 하나입니다(XFS / ext4). 삭제된 볼륨이 남긴 매핑을 에이전트가 넘겨받는 도중에 노드가 대기로 바뀐 경우이며, 활성 에이전트가 한도를 적용할 때까지 PV에 남습니다.

`limitInForce`: `previous`

#### 가능한 원인

1. `ha.activeFile`이 설정되어 있고 이 노드에 파일이 없습니다. 외부 HA 도구가 이 노드를 대기로 만들었습니다.
2. `ha.activeFile`이 컨테이너 안에 없는 호스트 경로라서 인스턴스가 항상 대기입니다.

#### 확인 방법

```bash
kubectl -n $NS logs $POD | grep -E "HA standby|HA active marker"
kubectl -n $NS get daemonset nfs-quota-agent -o jsonpath='{.spec.template.spec.containers[0].args}{"\n"}'   # --ha-active-file
kubectl exec -n $NS $POD -- ls -l <path-given-to---ha-active-file>
curl -s http://localhost:9090/metrics | grep nfs_quota_agent_ha_active   # port-forward 후
```

#### 해결 방법

활성 인스턴스를 확인합니다. 마커 파일은 HA 도구를 통해서만 만들거나 지우고, `ha.activeFile`은 `state.path`(기본값 `/var/lib/nfs-quota-agent`) 아래의 경로로 설정합니다. 에이전트는 컨테이너 안에서 읽고, 호스트의 HA 도구는 `state.hostPath` 아래에서 접근합니다([HA and DR](ha-dr.md#2-the-signal-a-file-not-a-protocol)).

#### 재시도와 해제

대기 중에는 재시도하지 않습니다. 마커가 생기면 에이전트가 전체 동기화를 실행합니다.

## 원인이 없는 경우

### 상태가 없는 PV

어노테이션이 없으면 처리되지 않은 것이며, 강제 중이 아니라 알 수 없음으로 간주하십시오.

| 원인 | 확인 |
|---|---|
| NFS 서버 노드에서 에이전트가 실행 중이 아님 | `kubectl -n $NS get pod -o wide`; `kubectl get nodes -l nfs-server=true` |
| PV가 `Bound`가 아니거나, NFS 또는 `config.provisionerName` 드라이버의 CSI가 아니거나, (`config.processAllNFS` 없이) 그 이름의 `pv.kubernetes.io/provisioned-by`가 없는 네이티브 NFS PV | `kubectl get pv $PV -o yaml` |
| 디렉토리가 이 노드에 없음(실행 중인 에이전트가 본 적 없음) | `ls -ld "$DIR"`; 로그 `Directory does not exist, skipping quota` |
| 이 인스턴스가 HA 대기 | [`HAStandby`](#hastandby) |
| 아직 측정 전(큰 디렉토리는 이후 동기화를 기다림)이거나 겹침 확인용 PV 목록을 읽지 못함 | 로그 `not measured yet` / `cannot check for overlapping PV paths` |
| NFS 경로 또는 스토리지 용량 없음 | PV의 로그 |

### 쓰기가 한도를 넘어 성공함

ext4에서 커널은 `CAP_SYS_RESOURCE`를 가진(root) 사용자에게 프로젝트 하드 리밋을 강제하지 않습니다. 따라서 `no_root_squash` export에서는 root 파드가 쿼타를 넘겨 씁니다. XFS와 btrfs는 강제합니다(출처: [AGENTS.md](../AGENTS.md), [README](../README-ko.md#리밋이-강제되는지-확인)). 서버에서 `sudo exportfs -v`로 확인합니다. `root_squash`를 유지하고 테넌트는 non-root로 실행하십시오. 그 외에는 [`LimitsNotEnforced`](#limitsnotenforced)를 확인합니다.

### 차트가 values를 거부함

`helm install`, `upgrade`, `template`는 아무것도 바꾸기 전에 실패합니다. 키를 지목하는 줄을 고치십시오([values 검증](../README-ko.md#values-검증)). 흔한 메시지:

| 메시지 | 해결 |
|---|---|
| `nodeSelector must not be empty. ...` | NFS 서버 노드만 매칭하는 `nodeSelector`를 유지하고 노드에 라벨을 붙입니다 |
| `at '/config/processAllNFS': got string, want boolean` | 문자열 `"false"`는 기능을 켭니다. `--set`을 쓰고(`--set-string` 아님), values 파일에서는 따옴표 없는 `false`를 씁니다 |
| `at '/nfsExport/hostPath': 'data' does not match pattern ...` | 호스트 경로는 절대 경로여야 합니다 |
| `at '/config/syncInterval': got number, want string` | `30s` 같은 Go duration으로 씁니다 |

## 알림

`metrics.prometheusRule.enabled`일 때만 설치됩니다.

### NFSQuotaUsageHigh

볼륨 사용량이 5분 동안 한도의 90%를 넘었습니다. [`QuotaNearLimit`](#quotanearlimit) 참고.

### NFSQuotaUsageExceeded

볼륨 사용량이 5분 동안 한도 이상입니다. 쓰기가 거부됩니다(ext4의 root 제외). [`QuotaExceeded`](#quotaexceeded) 참고.

### NFSQuotaAgentDown

`nfs_quota_agent_info` 시리즈가 1분 동안 없습니다. 파드와 `/ready` 본문을 확인합니다: [Ready가 되지 않으면](../README-ko.md#ready가-되지-않으면).

### NFSQuotaPVFailed

PV가 동기화 간격 두 번(최소 300초) 넘게 `failed`입니다. `reason` 라벨이 위의 절을 가리킵니다: [`LimitsNotEnforced`](#limitsnotenforced), [`UnsafeShrinkRejected`](#unsafeshrinkrejected), [`EnforcementFailed`](#enforcementfailed), [`FilesystemUnavailable`](#filesystemunavailable), [`UnsafePath`](#unsafepath), [`PathOverlap`](#pathoverlap), [`PolicyUnavailable`](#policyunavailable), [`ProjectIDExhausted`](#projectidexhausted), [`StorageClassBindingPathFallbackRejected`](#storageclassbindingpathfallbackrejected). 실행 중인 에이전트가 직접 확인한 결과만 집계합니다.

### NFSQuotaLimitsNotEnforced

export의 프로젝트 쿼타 강제가 5분 동안 꺼져 있습니다. [`LimitsNotEnforced`](#limitsnotenforced) 참고. 보고에 프로젝트도 없는 XFS 또는 ext4 export에서는 15분 뒤 [`NFSQuotaLimitsUnknown`](#nfsquotalimitsunknown)도 발생합니다.

### NFSQuotaEnforcementUnknown

활성 에이전트가 강제 여부를 판정하지 못했습니다. 로그에 이유가 있습니다(`Could not determine whether quota limits are enforced`). 서버에서 `sudo xfs_quota -x -f -c 'state -p' "$MNT"`(XFS / ext4) 또는 `sudo btrfs qgroup show "$MNT"`를 실행합니다. PV는 여전히 `applied`로 보일 수 있습니다. 강제가 꺼져 있으면 [`LimitsNotEnforced`](#limitsnotenforced)를 보십시오.

### NFSQuotaSyncStale

기본값으로 동기화 간격의 10배 동안 성공한 전체 동기화가 없거나, 시작 이후 한 번도 없습니다. 이 상태가 5분 지속되면 알림이 발생합니다. 상태가 갱신되지 않습니다. 로그의 `quota sync failed`와 `/ready` 본문을 확인합니다.

### NFSQuotaUsageSampleStale

같은 시간 동안 완료된 사용량 샘플이 없어(알림은 5분을 더 기다립니다) 사용량 메트릭, 알림, 사용량 이벤트가 오래된 값입니다. 쿼타 리포트나 디렉토리 순회가 멈췄거나 느립니다. 멈춘 명령은 에이전트를 재시작할 때까지 샘플링을 중단시킵니다.

수집이 느릴 때 이 알림의 한계 두 가지입니다(임계값은 `syncStaleSeconds`).

- 값의 시각은 그 수집이 시작된 시각입니다. 그래서 수집이 완료되고 있어도 발생할 수 있습니다. 이 시계열의 이전 값이 없는 Prometheus에서는 다음 샘플이 올 때까지, 그리고 샘플 간격이 임계값에 5분을 더한 것보다 길면 샘플 사이에 발생합니다.
- 샘플이 그보다 짧은 간격으로 계속 오면, 값이 임계값보다 오래되어도 알리지 않습니다. 값의 나이는 `time() - nfs_quota_usage_sample_timestamp_seconds`로 확인합니다(첫 샘플 전에는 메트릭이 `0`입니다).

### NFSQuotaVerificationFailing

쿼타 명령은 성공했지만 파일시스템이 요청한 한도를 보고하지 않았습니다. PV는 [`EnforcementFailed`](#enforcementfailed)입니다. 로그의 `read-back verification failed` 또는 `audit.enabled`일 때 `audit --action=VERIFY_FAILED`를 확인합니다.

### NFSQuotaLimitsUnknown

활성 에이전트가 15분 동안 한도를 읽지 못했습니다. [한도를 읽지 못함](#한도를-읽지-못함) 참고.

## 이벤트

`events.enabled`일 때만 `default` 네임스페이스에 생성되며 만료됩니다.

### QuotaApplied

Normal: 한도를 적용하거나 갱신하고 다시 읽어 확인했습니다. 조치할 것이 없습니다.

### QuotaApplyFailed

Warning: 적용이 실패했거나, 경로를 거부했거나, 한도가 강제되지 않습니다. PV의 원인을 확인합니다: [`EnforcementFailed`](#enforcementfailed), [`UnsafePath`](#unsafepath), [`PathOverlap`](#pathoverlap), [`LimitsNotEnforced`](#limitsnotenforced).

### QuotaVerificationFailed

Warning: 명령은 성공했지만 다시 읽은 값이 다릅니다. [`EnforcementFailed`](#enforcementfailed) 참고.

### QuotaShrinkRejected

Warning: [`UnsafeShrinkRejected`](#unsafeshrinkrejected) 참고.

### PolicyClamped

Normal: `QuotaPolicy`의 `maxQuota`가 한도를 PV 용량보다 낮췄습니다. 원치 않으면 정책을 바꿉니다([우선순위](quotapolicy-design.md#3-precedence)).

### PolicyRejected

Warning: [`StorageClassBindingPathFallbackRejected`](#storageclassbindingpathfallbackrejected) 참고.

### QuotaDrifted

Warning: `QuotaPolicy`가 관리하는 볼륨의 주기 확인에서 디스크의 한도가 에이전트가 적용한 값과 다르거나 행이 없습니다. 파일시스템의 리포트 명령으로 비교하고([`EnforcementFailed`](#enforcementfailed) 참고) 누가 바꿨는지 확인합니다. 그 밖에는 에이전트가 변하지 않은 한도를 다시 읽지 않으므로, 다시 적용하려면 재시작합니다. XFS와 ext4에서 매핑 줄이 사라진 경우는 예외입니다. 전체 동기화가 [그 줄을 다시 기록하면](#enforcementfailed) condition도 해소됩니다. 다른 줄과 충돌해 사라진 줄을 다시 기록하지 못할 때에도 `Quota mapping for PV ... is not restored`와 함께 이 Event를 한 번 보냅니다(정책이 관리하지 않는 볼륨 포함).

### UsageAboveLimit

Warning: 한도는 적용 중이지만 적용 시점에 디렉토리에 이미 더 많은 데이터가 있어 새 쓰기가 실패할 것으로 예상됩니다(ext4의 root는 예외). 공간을 비우거나 용량을 늘립니다. 한도를 적용하거나 다시 적용할 때만 남습니다([data already in the directory](integration-contract.md#data-already-in-the-directory)).

### QuotaNearLimit

Normal: 샘플된 사용량이 한도의 90%를 넘고 100% 미만입니다. 공간을 비우거나 용량을 늘립니다. 그 상태가 유지되면 24시간 뒤에 반복하며, 사용량이 85% 아래로 내려갔다가 다시 넘으면 바로 알립니다. 사용량 샘플 한 번은 사용량 이벤트를 최대 50개 남기고 나머지는 다음 샘플에서 남깁니다. 재시작이나 failover 뒤에는 다시 알립니다.

### QuotaExceeded

Warning: 샘플된 사용량이 한도 이상이며 쓰기가 실패합니다(ext4의 root는 예외). 공간을 비우거나 용량을 늘립니다. `QuotaNearLimit` 직후라도 한도에 도달하면 알리고 그 뒤 24시간마다 반복합니다. 85% 아래 해제와 샘플당 50개 제한은 [`QuotaNearLimit`](#quotanearlimit)과 같습니다.
