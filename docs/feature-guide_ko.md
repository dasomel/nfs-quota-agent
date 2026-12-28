# NFS Quota Agent - 기능 가이드

NFS Quota Agent는 Kubernetes 환경에서 NFS 스토리지 쿼터를 모니터링하고 관리하기 위한 웹 대시보드를 제공합니다. 이 가이드는 실제 테스트 환경을 기반으로 각 기능을 설명합니다.

## 사전 요구사항

- NFS CSI 드라이버가 설치된 Kubernetes 클러스터
- Helm 차트로 배포된 NFS Quota Agent
- XFS, ext4 또는 Btrfs 파일시스템의 NFS 서버 (Btrfs는 qgroup 쿼타를 사용하며, 대상 디렉토리는 서브볼륨이어야 하고 `btrfs quota enable`을 통해 쿼타가 활성화되어 있어야 함)
- 모든 기능 활성화 (`--enable-ui`, `--enable-audit`, `--enable-auto-cleanup`, `--enable-history`, `--enable-policy`)

---

## 1. 대시보드 & Quotas 탭

![대시보드 Quotas](screenshots/01-dashboard-quotas.png)

**Quotas** 탭은 기본 화면으로, NFS 스토리지의 실시간 현황을 보여줍니다.

### 요약 카드

| 카드 | 설명 | 예시 |
|------|------|------|
| **DISK TOTAL** | NFS 익스포트 전체 디스크 용량 | 974.6 GiB (/export) |
| **DISK USED** | 현재 디스크 사용량 (퍼센트 바 포함) | 31.8 GiB (3.3%) |
| **DISK AVAILABLE** | 남은 여유 공간과 파일시스템 유형 | 942.8 GiB, XFS/ext4/Btrfs |
| **TOTAL DIRECTORIES** | 쿼터가 설정된 디렉토리 수 | 4개 |

### 상태 표시

| 상태 | 조건 | 색상 |
|------|------|------|
| **OK** | 사용량 < 쿼터의 90% | 녹색 |
| **Warning** | 사용량 >= 쿼터의 90% | 노란색 |
| **Exceeded** | 사용량 >= 쿼터의 100% | 빨간색 |

### 디렉토리 쿼터 테이블

각 행은 다음 정보를 표시합니다:
- **Directory**: 디렉토리명 (클릭하면 파일 브라우저 확장)
- **PV**: PersistentVolume 이름과 바인딩 상태 (Bound 뱃지)
- **PVC**: PersistentVolumeClaim 이름과 네임스페이스
- **Used / Quota**: 현재 사용량 대비 설정된 한도
- **Usage**: 시각적 진행 바와 퍼센트 수치
- **Status**: 색상 코딩 뱃지 (OK / Warning / Exceeded / No Quota / Orphaned)

기본적으로 사용률(%)이 높은 순서로 정렬됩니다. 컬럼 헤더를 클릭하여 정렬을 변경할 수 있습니다.

### 테스트 결과 분석

- **db-backup**: 50.0 MiB / 50.0 MiB (100%) — **Exceeded** 상태, 빨간색 프로그레스 바
- **logs-storage**: 180.0 MiB / 200.0 MiB (90%) — **Warning** 상태, 노란색 프로그레스 바
- **app-data**: 45.0 MiB / 100.0 MiB (45%) — **OK** 상태, 녹색 프로그레스 바
- **staging**: PV 바인딩 없는 고아 디렉토리 — **No Quota** 상태

---

## 2. Orphans 탭

![Orphans 탭](screenshots/02-orphans.png)

**Orphans** 탭은 NFS 서버에 존재하지만 클러스터에 대응하는 PersistentVolume이 없는 디렉토리를 관리합니다.

PersistentVolume의 디렉토리이거나, 그 안에 있거나, 그것을 포함하는 디렉토리는 PV의 phase와 관계없이 목록에 나오지 않고 삭제되지 않습니다. 파일시스템이 쓰는 `lost+found` 디렉토리도 건너뜁니다. 에이전트는 삭제 직전에 다시 확인하며, PV 목록을 조회할 수 없으면 삭제를 거부합니다. 따라서 다음과 같이 동작합니다.

- PV가 export된 base path나 그 상위 디렉토리를 포함하면 고아가 보고되지 않으며, 에이전트는 경고 로그를 남깁니다. `share`만 있고 `subDir`가 없는 CSI PV는 share 전체를 마운트하므로 그 아래가 모두 보호됩니다. 에이전트는 서버나 노드를 비교하지 않으므로 다른 NFS 서버의 PV와 다른 노드의 `local`, `hostPath` PV도 똑같이 적용됩니다.
- 에이전트는 `--nfs-server-path`만 믿지 않습니다. PV 경로가 `/srv/nfs/team/data`이면 base path 아래의 `nfs/team/data`, `team/data`, `data`도 보호합니다. 우연히 같은 이름을 가진 고아는 남습니다.
- 삭제할 디렉토리는 먼저 같은 위치에서 `.nqa-delete-<id>`로 이름을 바꿉니다. 도중에 중단되면 에이전트가 시작할 때 남은 디렉토리를 로그로 알리고, dry-run이 꺼진 다음 자동 정리에서 삭제합니다.
- PV의 위치를 확신할 수 없으면 아무것도 보고하거나 삭제하지 않습니다. PV 경로가 base path 아래의 심볼릭 링크를 지나거나 `..`를 포함하는 경우, 설정된 provisioner의 CSI 볼륨에 `share`가 없는 경우가 해당합니다. 에이전트는 경고 로그를 남깁니다.

에이전트는 자기 클러스터의 PV만 알 수 있습니다. Dry-run을 끄기 전에 다음을 확인하십시오.

- `--nfs-server-path`가 base path에 마운트된 서버 경로와 일치하는지 확인합니다. 잘못되어 있으면 export 전체를 가리키는 PV나, base path가 export 디렉토리보다 상위인 구성 등을 알아보지 못합니다.
- `--nfs-server-path`와도 base path와도 다른 호스트 경로로 export 전체를 포함하는 `local`, `hostPath` PV가 없는지 확인합니다. 컨테이너에서는 base path가 다른 호스트 디렉토리의 마운트이므로 이런 경우가 생길 수 있습니다.
- 다른 CSI 드라이버의 PV가 이 export를 쓰지 않는지 확인합니다. 그 드라이버도 경로를 `share`와 `subDir`로 표기한다면 괜찮습니다. 에이전트는 다른 속성을 읽지 못하며, 설정된 provisioner의 볼륨에 `share`가 없을 때만 정리를 멈춥니다.
- 다른 클러스터가 쓰는 디렉토리, PV 없이 직접 마운트하는 Pod가 쓰는 디렉토리, bind mount나 같은 데이터의 다른 export로 접근하는 디렉토리가 없는지 확인합니다.

### 설정 카드

| 카드 | 설명 |
|------|------|
| **AUTO-CLEANUP** | 자동 정리 활성화 여부 |
| **MODE** | Dry-Run (미리보기) 또는 Live (실제 삭제) |
| **GRACE PERIOD** | 삭제 가능 전 대기 시간 |
| **ORPHANED** | 감지된 고아 디렉토리 수 |

### 고아 디렉토리 테이블

| 컬럼 | 설명 |
|------|------|
| 체크박스 | 일괄 삭제를 위한 선택 (Live 모드만) |
| Directory | 확장 가능한 디렉토리명 |
| Path | 전체 파일시스템 경로 |
| Size | 디렉토리 크기 |
| First Seen | 고아 최초 감지 시점 |
| Age | 감지 후 경과 시간 |
| Status | "Can Delete" (유예기간 지남) 또는 "In Grace Period" (유예기간 중) |

### 정리 워크플로우

1. 에이전트가 대응하는 PV가 없는 디렉토리를 감지
2. 디렉토리가 유예기간에 진입 (설정 가능, 기본값: 24시간)
3. 유예기간 이후 상태가 "Can Delete"로 변경
4. **Live 모드**: UI에서 선택하거나 **Clean Up**을 사용해 삭제. 둘 다 대상 경로를 먼저 보여 주고 그 경로만 한 번의 요청으로 삭제([API](web-ui_ko.md#post-apiorphansdelete-listed) 참고. 이전 버전 에이전트에는 없음)
5. **Dry-Run 모드**: 미리보기만, 실제 삭제 없음

---

## 3. Trends 탭

![Trends 탭](screenshots/03-trends.png)

**Trends** 탭은 용량 계획을 위한 시간별 스토리지 사용 추이를 추적합니다. 컬럼의 기간보다 짧게 비교한 변화량에는 실제 비교한 기간을 함께 표시하고(기준 샘플이 없으면 대시) 표 위에 안내문을 보여 줍니다. 측정한 변화가 0이면 "0 B"로 표시합니다. 사용자 지정 차트 범위가 가장 오래된 샘플보다 먼저 시작하면 언제부터의 데이터가 있는지 알려줍니다.

### 요약 카드

| 카드 | 설명 | 예시 |
|------|------|------|
| **HISTORY ENTRIES** | 기록된 총 스냅샷 수 | 100 |
| **TRACKED PATHS** | 모니터링 중인 디렉토리 수 | 6 |
| **RETENTION** | 히스토리 보관 기간 | 720h (30일) |

### 보관 기간과 해상도

`--history-interval`(기본 5m)마다 스냅샷을 저장합니다. 오래된 샘플은 구간마다 마지막 하나만 남깁니다.

| 샘플 나이 | 보관 |
|-----------|------|
| 25시간 이내 | 모든 스냅샷 |
| 8일 이내 | 1시간에 하나 |
| 30일 이내 | 6시간에 하나 |
| 그 이상 | `--history-retention`이 기본값(720h) 이하이면 디렉토리마다 가장 긴 비교의 기준이 되는 샘플 하나만 남깁니다. 더 길게 설정하면 31일까지 6시간에 하나, 그 뒤로 하루에 하나를 남깁니다 |

따라서 위 구간에서 7일 변화량의 기준 샘플은 7일보다 최대 1시간, 30일 변화량은 30일보다 최대 6시간 더 오래된 것입니다. 삭제된 디렉토리의 샘플은 보관 기간이 지난 뒤 4일 안에 버립니다.

저장소는 최대 400,000개의 샘플을 보관합니다. 기본값에서 약 700개 디렉토리까지는 위 구간이 그대로 적용됩니다. 그보다 많으면 구간이 두 배씩(최대 8배) 늘어나며, 이때 30일 기준 샘플은 30일보다 최대 4일 더 오래될 수 있습니다. **30일 동안 존재한 디렉토리의 30일 기준 샘플은 5,000개 디렉토리까지 보장합니다**(간격 5m, 보관 720h). 그 이상은 모두 담을 수 없어서 중간 샘플을 오래된 것부터 먼저 버리고, 그 다음 30일 기준 샘플, 마지막으로 최신 샘플을 버립니다. 이 경우 30일 변화량은 결국 30일보다 짧은 기간을 비교하게 되며 불완전하다고 표시됩니다. `/api/trends` 응답 하나에는 모든 디렉토리를 합쳐 약 50,000개까지만 담습니다.

요청한 기간보다 히스토리가 짧으면 가장 오래된 샘플을 기준으로 계산합니다. `/api/trends`의 `changeWindows`는 실제로 비교한 기간(`spanSeconds`)과 `complete: false`를, `/api/history`는 `coverage`로 같은 정보를 알려줍니다.

v0.6.0과 v0.7.0의 히스토리 파일은 샘플 하나씩 읽어 첫 스냅샷에서 새 형식으로 다시 쓰므로, 업그레이드 후 첫 시작도 차트 기본 제한 `128Mi` 안에서 동작합니다(100,000개 항목으로 측정). 이 두 릴리스는 샘플을 최대 100,000개까지 보관하며 기본 제한에서 OOM으로 종료될 수 있으므로, 히스토리를 켠 채 사용하는 동안에는 `resources.limits.memory`를 `512Mi` 이상으로 설정하십시오. v0.7.0은 새 형식을 읽지 못하므로 다운그레이드하면 히스토리가 비어 있는 상태로 시작합니다. 내용을 해석할 수 없는 파일은 `<history path>.unreadable.<UTC 시각>`으로 이름을 바꾸며, 최신 3개만 남깁니다. 파일을 열거나 읽을 수 없으면(권한 또는 디스크 오류) 파일을 그대로 두고 기록하지 않으며, 간격마다 다시 시도합니다.

### 사용량 추이 테이블

| 컬럼 | 설명 |
|------|------|
| Directory | 디렉토리명 |
| Current | 현재 사용량 |
| Quota | 설정된 한도 |
| 24H Change | 최근 24시간 사용량 변화 |
| 7D Change | 최근 7일 사용량 변화 |
| 30D Change | 최근 30일 사용량 변화 |
| Trend | 방향 화살표: ↑ (증가), → (안정), ↓ (감소) |

### 추이 분석

- **logs-storage**: 모든 기간에서 +180 MiB, ↑ 추세 — 빠르게 증가 중
- **db-backup**: +50 MiB, ↑ 추세 — 꾸준한 증가
- **app-data**: +45 MiB, ↑ 추세 — 완만한 증가
- **old-app-data / temp-upload**: 쿼터 없음, → 안정
- **staging**: 빈 고아 디렉토리, → 안정

---

## 4. Policies 탭

![Policies 탭](screenshots/04-policies.png)

**Policies** 탭은 네임스페이스 수준의 스토리지 정책과 위반 사항을 표시합니다. 이 탭은 **자문(advisory)
용 정보 제공 화면**입니다 — 실제 쿼터 적용에는 영향을 주지 않으며, 실제 쿼터는 PV 자신이 요청한 용량(또는
활성화된 경우 `QuotaPolicy` 커스텀 리소스, [`quotapolicy-design.md`](quotapolicy-design.md) 참고) 기준으로
결정됩니다. 여기서 "위반"으로 표시된 네임스페이스도 PV가 요청한 쿼터를 그대로 받습니다.

### 네임스페이스 정책

정책은 두 가지 소스에서 파생됩니다 (우선순위 순):
1. **LimitRange** — PersistentVolumeClaim용 Kubernetes LimitRange
2. **Annotation** — 네임스페이스 어노테이션 (`nfs.io/default-quota`, `nfs.io/max-quota`)

| 컬럼 | 설명 |
|------|------|
| Namespace | Kubernetes 네임스페이스 |
| Source | 정책 소스 (LimitRange 뱃지) |
| Min | 최소 허용 PVC 크기 |
| Default | LimitRange(`default`, 없으면 `defaultRequest`) 또는 `nfs.io/default-quota` 어노테이션의 기본 크기. 표시 전용이며 에이전트는 볼륨에 적용하지 않음 |
| Max | 최대 허용 PVC 크기 |
| ResourceQuota | 네임스페이스 스토리지 쿼터 사용량 (예: 300Mi / 1Gi = 29%) |

### 테스트 정책 예시

- **default** 네임스페이스: LimitRange 50Mi-500Mi, 기본값 100Mi, ResourceQuota 300Mi/1Gi (29% 사용)
- **test-ns** 네임스페이스: LimitRange 10Mi-200Mi, 기본값 50Mi, ResourceQuota 없음

### 정책 위반

PVC 요청이 네임스페이스의 최대 쿼터를 초과하거나 최소값보다 작을 경우, 하단 테이블에 위반 사항이 표시됩니다:
- 네임스페이스, PVC명, PV명
- 요청 크기 대 최대 허용량
- 위반 유형 (exceeds_max / below_min)

### 정책 설정 방법

```yaml
# PVC 스토리지 제한을 위한 LimitRange
apiVersion: v1
kind: LimitRange
metadata:
  name: storage-limits
  namespace: default
spec:
  limits:
  - type: PersistentVolumeClaim
    max:
      storage: 500Mi
    min:
      storage: 50Mi
    default:
      storage: 100Mi
---
# 네임스페이스 총 스토리지 제한을 위한 ResourceQuota
apiVersion: v1
kind: ResourceQuota
metadata:
  name: storage-quota
  namespace: default
spec:
  hard:
    requests.storage: 1Gi
    persistentvolumeclaims: "10"
```

> **참고**: Helm 차트 배포 시 RBAC에 `limitranges`, `resourcequotas`, `namespaces` 리소스에 대한 읽기 권한이 필요합니다. 최신 차트에는 이미 포함되어 있으므로 `helm upgrade`로 업데이트하세요.

---

## 5. Audit Logs 탭

![Audit Logs 탭](screenshots/05-audit-logs.png)

**Audit Logs** 탭은 쿼터 작업의 감사 로그를 보여줍니다 (`--enable-audit`).

### 필터

| 필터 | 옵션 |
|------|------|
| **Action** | All Actions, CREATE, UPDATE, DELETE, CLEANUP |
| **Limit** | 50, 100, 500, 1000 건 |
| **Fails only** | 실패한 작업만 표시 |

### 로그 항목 컬럼

| 컬럼 | 설명 |
|------|------|
| Timestamp | 작업 시간 |
| Action | CREATE / UPDATE / DELETE / CLEANUP |
| PV Name | 연관된 PersistentVolume |
| Namespace | Kubernetes 네임스페이스 |
| Path | NFS 디렉토리 경로 |
| Quota | 적용된 쿼터 크기 |
| Status | 성공 (녹색 체크) 또는 실패 (빨간 X + 에러 메시지) |

### 감사 추적의 이점

- 쿼터 CREATE/UPDATE/DELETE 및 고아 디렉토리 CLEANUP 이벤트 추적
- 실패한 작업 식별 및 문제 해결
- 컴플라이언스 및 변경 관리 문서화
- 작업 유형별 필터링으로 특정 작업 집중 분석

### 기록되는 내용

| Action | 시점 | 비고 |
|--------|------|------|
| CREATE / UPDATE | 에이전트가 한도를 적용할 때 (성공/실패 모두) | |
| UPDATE `mapping_restored` | 사라진 매핑 줄을 다시 기록하려고 지금 적용 중인 한도를 다시 적용할 때 (XFS / ext4) | 이전 한도와 새 한도가 같습니다 |
| DELETE `pv_deleted` | 에이전트가 한도를 적용했던 PV가 삭제될 때 | PV 이름, 경로, 프로젝트. PV가 없어졌다는 기록이지 한도를 제거했다는 뜻이 아닙니다. 한도와 프로젝트 매핑은 호스트에 남습니다 |
| DELETE `path_taken_over` | 다른 PV가 경로나 프로젝트를 사용해 삭제된 볼륨의 매핑을 제거할 때 | `replaced_by_pv`가 새 PV. 이전 PV 이름은 이 시점에 알 수 없습니다 |
| DELETE `orphan_removed` | 고아 디렉토리의 프로젝트 매핑을 제거할 때 | PV 이름 없음 |
| DELETE `cleanup_command` | `--audit-log`를 준 `cleanup` 명령어가 프로젝트의 리밋을 해제하고 매핑을 삭제할 때 줄을 지우기 전에 리밋을 다시 읽어 확인하며, 이 export의 것이 보이지 않는 PV 목록(`--allow-empty-pv-list`로 무시)이나 `--path`/`--nfs-server-path`와 모순되는 목록은 거부합니다. | PV 이름 없음. 실패하면 오류와 함께 실패로 기록합니다 |
| DELETE `cleanup_leftover` | 같은 명령어가 남은 이름 줄(`/etc/projects` 줄 없음)을 해당 ID의 리밋이 없다고 다시 읽힌 뒤 삭제합니다. 리밋은 설정하지 않습니다 | PV 이름과 경로 없음. 실패하면 오류와 함께 실패로 기록합니다 |
| CLEANUP | 고아 디렉토리 또는 중단된 정리가 남긴 디렉토리를 삭제할 때 | 고아 디렉토리 삭제가 실패하거나 거부되면 오류와 함께 실패로 기록합니다. 남은 디렉토리는 실제 삭제 시도만 기록하며, 같은 디렉토리의 같은 실패는 내용이 바뀌거나 에이전트가 재시작될 때까지 한 번만 기록합니다. 에이전트가 붙이는 이름 형식(`.nqa-delete-<16진수 32자리>`)의 디렉토리만 남은 디렉토리로 취급합니다 |

사유는 로그 파일과 API의 `reason` 필드에 있고 `audit` 명령은 항목 뒤에 출력하며, 탭의 표에는 표시되지 않습니다. 그 밖의 `ALLOCATE`, `VERIFY_FAILED`, `binding_rejected`, `decision_updated`는 모두 한도 적용에 관한 항목입니다.

기록되지 않는 것: 에이전트가 실행 중이 아닐 때 삭제되었거나 한도를 적용하기 전에 삭제된 PV, standby 인스턴스의 거부, `--audit-log` 없이 실행한 `cleanup` 명령어의 삭제. 감사 로그 쓰기가 실패하면 로그만 남기고 작업은 계속됩니다.

---

## 키보드 단축키

| 키 | 동작 |
|----|------|
| `R` | 데이터 새로고침 |
| `1`-`5` | 탭 전환 |
| `/` | 검색창 포커스 |

---

## 다크 모드

오른쪽 상단의 달 아이콘을 클릭하면 다크 모드로 전환됩니다. 테마 설정은 localStorage에 저장됩니다.

---

## API 참조

대시보드의 모든 데이터는 REST API로 접근 가능합니다. 토큰을 설정했다면([Web UI 인증](web-ui_ko.md#인증)) 각 명령에 `-H "Authorization: Bearer $TOKEN"`을 추가하세요:

```bash
# 상태 요약
curl http://localhost:8080/api/status

# PV/PVC 정보를 포함한 쿼터 목록
curl http://localhost:8080/api/quotas

# 감사 로그 (필터 적용)
curl "http://localhost:8080/api/audit?limit=100&action=CREATE"

# 고아 디렉토리
curl http://localhost:8080/api/orphans

# 사용량 추이
curl http://localhost:8080/api/trends

# 네임스페이스 정책
curl http://localhost:8080/api/policies

# 정책 위반
curl http://localhost:8080/api/violations

# 디렉토리 파일 브라우저
curl "http://localhost:8080/api/files?path=/export/default/app-data"
```
