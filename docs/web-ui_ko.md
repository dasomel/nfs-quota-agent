# 웹 UI 가이드

NFS Quota Agent는 NFS 쿼터를 모니터링하고 관리하기 위한 웹 기반 대시보드를 제공합니다.

## 웹 UI 활성화

```bash
# CLI
nfs-quota-agent run --enable-ui --ui-addr=:8080

# Helm
helm install nfs-quota-agent ./charts/nfs-quota-agent \
  --set webUI.enabled=true \
  --set webUI.addr=":8080"
```

CLI로 실행한 경우 `http://<host>:8080`으로 접속합니다. 차트는 `hostNetwork`나 `hostPort`를 쓰지 않고 `ClusterIP` Service(포트 `service.uiPort`, 기본값 8080)로 UI를 노출하므로, 포트 포워딩 후 `http://localhost:8080`으로 접속합니다:

```bash
kubectl -n <namespace> port-forward svc/nfs-quota-agent 8080:8080
```

## 인증

기본값에서는 대시보드 API(`/api/*`)에 인증이 없으며, 에이전트가 시작할 때 경고를 남깁니다. 베어러 토큰을 설정하면 모든 `/api/` 요청에 `Authorization: Bearer <token>`이 필요합니다. 페이지 자체(`/`)는 인증 없이 열립니다.

토큰은 `NFS_QUOTA_UI_AUTH_TOKEN` 환경 변수에서 읽으며(앞뒤 공백 제거) 플래그는 없습니다. `run --enable-ui`와 `ui`에 모두 적용됩니다. 출력 가능한 ASCII 문자를 사용하세요.

Helm에서는 릴리스 네임스페이스에 Secret을 만든 뒤 참조합니다:

```bash
openssl rand -hex 32 | tr -d '\n' > token
kubectl -n <namespace> create secret generic nfs-quota-agent-ui --from-file=token=token
rm token

helm upgrade --install nfs-quota-agent ./charts/nfs-quota-agent -n <namespace> \
  --set webUI.enabled=true \
  --set webUI.auth.existingSecret=nfs-quota-agent-ui
```

`webUI.auth.secretKey`(기본값 `token`)는 Secret의 키 이름입니다. Secret이나 키가 없으면 에이전트 컨테이너가 시작되지 않습니다. 환경 변수가 설정되어 있는데 비어 있거나 공백뿐이면 인증 없이 실행하지 않고 오류로 종료합니다. `run --enable-ui`에서는 쿼터 적용을 포함한 에이전트 전체가 멈춥니다. 인증 없이 실행하려면 변수를 설정하지 마세요. 토큰은 시작할 때 읽으므로 변경 후 DaemonSet을 재시작하세요.

API가 `401`을 반환하면 페이지는 내용을 가리고 토큰 입력 폼을 보여 줍니다. 로그인하면 대기 중인 조회 요청만 다시 보냅니다. 삭제나 정리 같은 작업은 다시 보내지 않으므로 직접 다시 실행하세요. 토큰은 해당 탭의 `sessionStorage`에만 보관됩니다. 대시보드는 평문 HTTP이므로 신뢰할 수 없는 네트워크에서는 앞단에 TLS를 두세요.

토큰 설정과 관계없이, 다른 출처(origin)의 브라우저가 보낸 `GET`, `HEAD`, `OPTIONS` 외의 요청에는 `403`을 반환합니다. `curl`처럼 `Origin`과 `Sec-Fetch-Site` 헤더가 없는 요청은 영향받지 않습니다. UI 앞에 리버스 프록시를 둔다면 `Host` 헤더를 유지해야 합니다. 페이지는 프레임에 넣을 수 없습니다.

---

## 대시보드 개요

![대시보드 개요](screenshots/01-dashboard-quotas.png)

Quotas 탭의 첫 화면은 어떤 볼륨에 문제가 있는지, 왜 그런지, 무엇을 해야 하는지를 보여 줍니다:

1. 한 줄 디스크 요약: 총 용량, 사용량, 남은 용량, 쿼터가 설정된 디렉토리 수.
2. 개수가 표시된 상태 칩: **실패**, **초과**(100% 이상), **경고**(90% 이상), **정상**, **쿼터 없음**. 칩을 누르면 표가 필터링되고 다시 누르면 해제됩니다. 적용 상태를 알 수 없으면 **실패**는 `0`이 아니라 대시(-)로 표시됩니다. 필터나 검색에 맞는 볼륨이 없으면 표가 그 사실을 알리고 해제 버튼을 보여 줍니다. 좁은 화면에서는 칩과 목록이 디스크 요약보다 먼저 나옵니다.
3. **조치 필요**: 실패, 초과, 경고 순으로 PVC(또는 디렉토리), 사용량과 한도, 한 문장 사유, 다음 조치, PV 이름 복사 버튼을 보여 줍니다. 제목에는 상태별 합계가 표시되고, 목록은 첫 화면에 온전히 들어가는 행만(한 행도 안 들어가는 작은 화면에서는 한 행) 보여 주고 창 크기를 바꾸면 다시 계산하며, **N개 모두 보기** / **접기**로 나머지를 엽니다. 실패 볼륨 중에서는 사유상 적용 중인 한도가 없는 것(`LimitsNotEnforced`, `FilesystemUnavailable`; `/api/quota-reasons`의 `limitInForce`)이 먼저, 그다음 사용률 순입니다.

실패한 볼륨은 PV에 `nfs.io/quota-status: failed`가 있는 볼륨이며, 디렉토리가 사라졌거나 이름으로만 매칭된 경우를 포함해 모든 실패 볼륨이 표시되고 집계됩니다. 여러 PV가 한 디렉토리에 매핑되면 디렉토리 행은 경로가 직접 일치하는 PV 중 이름순 첫 번째가 갖고, 나머지 실패 PV는 디렉토리를 공유한다는 표시와 함께 사용량 없이 별도 행이 됩니다. 경로가 export 밖을 가리키는 PV는 경로 없이 표시됩니다. 적용 상태는 클러스터보다 최대 3초 늦을 수 있습니다. 사유는 [연동 계약](integration-contract.md#reasons-for-failed)의 값이고, 알 수 없는 사유는 `EnforcementFailed`로 안내합니다. 단독 `ui` 명령에는 Kubernetes 클라이언트가 없으므로 문제가 없다고 하지 않고 적용 상태를 알 수 없다고 표시합니다.

디스크 도넛, **Usage by Namespace**(PVC만 집계), 상위 디렉토리 차트는 표 아래 **차트**에 접혀 있습니다.

### 공통 UI 기능
- **언어 토글 (Language Toggle)**: 헤더 우측의 `🇰🇷 KO` / `🇺🇸 EN` 버튼을 클릭하여 한국어와 영어를 손쉽게 토글할 수 있습니다. 설정 상태는 브라우저의 `localStorage`에 자동 저장됩니다.
- **자동 새로고침 (Auto-Refresh)**: ⏸️/▶️ 버튼과 새로고침 주기 선택박스(5초, 10초, 30초, 60초)를 통해 화면을 자동 갱신할 수 있습니다. 시스템 부하 및 대역폭 절약을 위해 현재 활성화된 탭의 API만 백그라운드로 갱신합니다.

### `status` 명령

`nfs-quota-agent status --path=/export`는 PersistentVolume 목록을 읽을 수 있으면(클러스터 내부 자격 증명 또는 `--kubeconfig`) 적용 상태를 보여 줍니다. 실패 볼륨은 `STATUS` 컬럼에 `FAILED <사유>`로 표시되고 맨 위에 옵니다. `ENFORCED` 컬럼은 적용된 한도가 표시된 쿼터와 다를 때만 나타납니다. 100칸을 넘지 않도록 긴 디렉토리 이름은 평소보다 짧게 자릅니다. `--nfs-server-path`(기본값 `/data`)는 에이전트와 같게 지정하세요. PV 경로가 그 아래에 없으면 경로의 마지막 요소로만 매칭하고 stderr에 경고를 한 번 출력합니다. 클러스터는 있지만 PV 목록을 읽지 못하면(권한 없음, 연결 불가, 5초 내 무응답) 적용 상태를 표시하지 않는다는 경고를 stderr에 출력하며 종료 코드는 그대로입니다. 클러스터가 없으면 경고 없이 이전과 같이 출력합니다. `--format=json`을 주면 같은 정보를 JSON 문서 하나로 출력하며 경고는 `warnings` 배열에도 담깁니다([필드](../README-ko.md#스크립트-사용-json-출력과-종료-코드)).

---

## 탭

### Quotas 탭

쿼터가 설정된 모든 디렉토리를 보여주는 메인 모니터링 뷰입니다.

**기능:**
- **정렬 가능한 컬럼**: 헤더 클릭으로 정렬합니다. 기본값은 심각도(실패, 초과, 경고, 정상, 쿼터 없음), 그다음 적용 중인 한도가 없는 실패 볼륨, 그다음 사용률 순입니다. 정렬, 검색, 상태 필터는 갱신 시에도 유지됩니다.
- **검색**: 디렉토리명, 경로, PV 이름, PVC, 네임스페이스, 실패 사유로 필터링할 수 있습니다.
- **확장 가능한 행**: 행 클릭 시 해당 디렉토리의 파일 브라우저가 하단에 열려 파일 및 디렉토리 내부 구성을 바로 확인할 수 있습니다.
- **사용량 바**: 쿼터 사용량의 시각적 표현.
- **CSV 내보내기**: **📥 Export CSV** 버튼을 통해 클라이언트 사이드에서 즉시 생성한 쿼터 현황 CSV 보고서를 다운로드할 수 있습니다.
- **상태 뱃지**: 볼륨당 하나(실패, 초과, 경고, 정상, 쿼터 없음)입니다. 실패한 볼륨에는 사유가 표시되며, 마우스를 올리면 설명과 다음 조치가 보입니다.
- **복사**: 긴 이름은 잘려 표시됩니다. 마우스를 올려 전체 이름을 보거나 복사 버튼을 사용하세요.
- **디스크 사용량 도넛 차트 (Donut Chart)**: Used vs Remaining 스토리지 링과 상태별 색상 아크를 제공하며, 중앙에 사용률을 표기하고 호버 시 바이트와 인간 친화적 크기 툴팁을 제공합니다.
- **디렉토리 사용량 가로 바 차트 (Horizontal Bar Chart)**: 사용량 상위 8개 디렉토리를 sequentialBlue mid step 색상으로 표시하고 나머지는 '기타'로 묶어 제공합니다. 바를 클릭하면 해당 디렉토리 검색 필터가 적용됩니다.

**컬럼:**
| 컬럼 | 설명 |
|------|------|
| Status | 실패 / 초과 / 경고 / 정상 / 쿼터 없음 (첫 번째 컬럼) |
| Directory | 디렉토리명 (클릭 시 파일 목록 확장) |
| PV | PersistentVolume 이름 및 바인딩 상태 |
| PVC | PersistentVolumeClaim 이름 및 네임스페이스 |
| Used | 현재 스토리지 사용량 |
| Quota | 설정된 쿼터 한도 |
| Remaining | 쿼터 남은 용량 (Quota - Used) |
| Usage | 퍼센트 바 및 수치 |

#### 파일 브라우저

행을 클릭하면 디렉토리 내용을 확장하여 볼 수 있습니다:
- 📁 디렉토리 우선 표시
- 📄 파일 크기 정보 포함
- 알파벳순 정렬

---

### Audit 탭

![Audit 탭](screenshots/05-audit-logs.png)

쿼터 작업 이력 조회 (`--enable-audit` 필요).

**기능:**
- **CSV 내보내기**: **📥 Export CSV** 버튼으로 감사 로그 내역을 CSV 파일로 다운로드합니다.
- **필터**: CREATE, UPDATE, DELETE, CLEANUP 액션별 필터링 및 실패한(Fails only) 로그만 모아보는 기능 지원.

**컬럼:**
| 컬럼 | 설명 |
|------|------|
| Timestamp | 작업 시간 |
| Action | CREATE / UPDATE / DELETE / CLEANUP |
| PV Name | 연관된 PersistentVolume |
| Namespace | Kubernetes 네임스페이스 |
| Path | 디렉토리 경로 |
| Quota | 적용된 쿼터 크기 |
| Status | 성공 (✓) 또는 실패 (✗) + 에러 메시지 |

---

### Orphans 탭

![Orphans 탭](screenshots/02-orphans.png)

고아 디렉토리 관리 (`--enable-auto-cleanup` 필요).

**정보 카드:**
- 정리 상태 (Enabled/Disabled)
- 모드 (Dry-Run/Live)
- 유예 기간
- 고아 디렉토리 수

**기능:**
- **Scan Now (즉시 스캔)**: 즉시 고아 디렉토리를 탐색하는 백엔드 스캔을 실행합니다.
- **Clean Up (일괄 정리)**: 유예 기간이 지난 모든 고아 디렉토리(경로, 크기, 경과 시간)를 인라인 확인 패널에 나열하고, 승인하면 그 경로만 한 번의 요청으로 삭제합니다. 패널이 열려 있는 동안 새로 삭제 대상이 된 디렉토리는 삭제하지 않습니다.
- **체크박스 선택**: 개별 고아 디렉토리를 선택하여 대상 삭제할 수 있습니다. 유예 기간 중인 고아 디렉토리는 체크박스가 비활성화되어 선택할 수 없습니다. 선택은 새로 고침 후에도 유지되며, 목록에서 사라졌거나 삭제할 수 없게 된 디렉토리는 선택에서 제외하고 알려 줍니다.
- **Delete Selected**: 선택한 고아 디렉토리를 삭제합니다 (Live 모드 전용, 대상 목록을 보여 주는 확인 패널을 거칩니다).
- **Btrfs 안내**: 파일시스템이 Btrfs 환경일 경우, Btrfs qgroup 관리 특성상 project/projid 기반 고아 정리 대상에서 제외됨을 명시하는 안내문이 노출됩니다.

**컬럼:**
| 컬럼 | 설명 |
|------|------|
| ☐ | 선택 체크박스 (Live 모드만, 유예 기간 중에는 비활성) |
| Name | 디렉토리명 |
| Path | 전체 경로 |
| Size | 디렉토리 크기 |
| First Seen | 고아 최초 감지 시점 |
| Age | 감지 후 경과 시간 |
| Status | Can Delete / In Grace Period |

#### 고아 삭제

**Live 모드** (cleanup.dryRun=false)에서:
1. 체크박스로 고아 선택
2. "Delete Selected" 또는 "Clean Up" 버튼 클릭
3. 확인 패널에 나열된 경로를 확인하고 승인합니다. **취소**(패널이 열리면 포커스됨) 또는 `Escape`를 누르면 삭제 없이 닫힙니다.
4. 나열된 고아 디렉토리를 한 번의 요청으로 제거합니다. 실행 중에는 삭제 버튼이 비활성화되며, 유예 기간 중인 디렉토리는 삭제하지 않습니다. "모두 삭제"가 아닌 결과는 경고(서버가 모든 경로를 거부했거나 삭제에 실패하면 오류)로 표시하고, 해당 경로와 이유를 모두 보여 줍니다. 요청 전체가 거부되면 페이지는 이 에이전트가 그 요청으로는 아무것도 지우지 않았으며 앞선 시도에서 디렉토리가 이미 삭제되었을 수 있다고만 알립니다. 그리고 목록을 다시 불러오고 사라진 선택 항목을 알려 줍니다. 삭제에 실패하면 디렉토리가 일부만 삭제되었을 수 있다고 알립니다. 이제 고아 목록에 없는 경로는 이미 삭제되었을 수 있다고 알립니다. 이름이 올바른 UTF-8이 아니거나 대체 문자 U+FFFD를 포함한 디렉토리는 대시보드에서 선택하거나 정리할 수 없습니다(호스트에서 제거하세요). 불러오는 중 메시지를 닫거나 `Escape`를 누르면 미리 보기가 취소되며, 삭제 진행 표시는 닫을 수 없습니다. 응답을 받지 못하면(네트워크 오류, 시간 초과, 프록시 오류 페이지) 결과를 알 수 없다고 알리고 목록을 다시 불러옵니다. 서버가 일부 또는 전부를 삭제했을 수 있습니다. `too_many_requests` 또는 `run_in_progress`를 담은 `429`도 삭제가 진행 중일 수 있으므로 같은 방식으로 알립니다. 목록을 불러오지 못하면 오류를 표시하고 이전 행과 선택을 유지합니다.

---

### Trends 탭

![Trends 탭](screenshots/03-trends.png)

사용량 히스토리 및 추이 조회 (`--enable-history` 필요).

**SVG 사용량 차트:**
사용량 상위 4개 디렉토리 경로 및 '기타(Other)' 통합 시리즈의 시간 경과에 따른 사용량 변화 이력을 다이내믹 SVG 라인 차트로 렌더링합니다. 범주형 팔레트 고정 순서, 직접 엔드 라벨링, 그리고 특정 시점의 모든 시리즈 상세 값을 표시하는 크로스헤어 호버 툴팁이 적용되어 있습니다.

**정보 카드:**
- 히스토리 항목 수
- 추적 중인 경로 수
- 보관 기간

**컬럼:**
| 컬럼 | 설명 |
|------|------|
| Directory | 디렉토리명 |
| Current | 현재 사용량 |
| Quota | 쿼터 한도 |
| 24h Change | 최근 24시간 사용량 변화 |
| 7d Change | 최근 7일 사용량 변화 |
| 30d Change | 최근 30일 사용량 변화 |
| Trend | ↑ (증가) / ↓ (감소) / → (안정) |

히스토리가 변화 컬럼의 기간보다 짧으면 셀에 실제로 비교한 기간(예: "2일 3시간 동안")을 함께 표시하고, 비교할 샘플이 없으면 대시를 표시하며, 표 위의 안내문이 일부 디렉터리의 이력이 변동 기간보다 짧다는 것을 알려줍니다. 측정한 변화가 0이면 "0 B"로 표시하고, 변화 컬럼의 대시는 데이터가 없음을 뜻합니다. 사용자 지정 차트 범위가 가장 오래된 샘플보다 먼저 시작하면 언제부터의 데이터가 있는지 표시합니다.

---

### Policies 탭

![Policies 탭](screenshots/04-policies.png)

네임스페이스 쿼터 정책 조회 (`--enable-policy` 필요). **자문(advisory)용입니다** — 이 화면은 정보
제공용이며 실제 쿼터 크기에는 영향을 주지 않습니다. 자세한 내용은
[`feature-guide_ko.md`](feature-guide_ko.md#4-policies-탭) 참고.

**표시 내용:**
- 네임스페이스 수준 쿼터 정책
- LimitRange 설정 (라벨 하단에 LimitRange의 실제 객체명 상세 노출)
- ResourceQuota 사용량 (객체명 및 상세 쿼터 리밋 정보)
- 정책 위반 사항 (Exceeds Max / Below Min 위반 배지)

---

## API 엔드포인트

웹 UI는 다음 REST API를 사용합니다:

| 엔드포인트 | 메서드 | 설명 |
|------------|--------|------|
| `/api/status` | GET | 디스크 및 쿼터 요약 |
| `/api/quotas` | GET | 전체 쿼터 목록 (PV별 적용 상태, 실패 사유, 적용 한도 포함) |
| `/api/quota-reasons` | GET | 실패 사유별 설명과 다음 조치 (영어/한국어) |
| `/api/config` | GET | 기능 플래그 |
| `/api/audit` | GET | 감사 로그 항목 |
| `/api/orphans` | GET | 고아 디렉토리 목록 |
| `/api/orphans/scan` | POST | 고아 스캔 즉시 실행 |
| `/api/orphans/cleanup`| POST | 고아 정리 실행 |
| `/api/orphans/delete` | POST | 개별 고아 삭제 |
| `/api/orphans/delete-listed` | POST | 나열한 고아만 삭제 |
| `/api/files` | GET | 디렉토리 내용 |
| `/api/history` | GET | 경로별 사용량 히스토리 (`path` 필수) |
| `/api/history/stats` | GET | 히스토리 저장소 통계 |
| `/api/trends` | GET | 사용량 추이 |
| `/api/policies` | GET | 네임스페이스 정책 |
| `/api/violations` | GET | 정책 위반 |

### `POST /api/orphans/cleanup`

유예 기간이 지난 고아를 **모두** 삭제합니다. 본문은 JSON이며 `dryRun`(또는 `dry_run`)의 기본값은 `true`입니다. 응답에는 `scanned`, `orphaned`, `eligible`, `skipped`, `cleaned` 개수가 담깁니다. 본문이 없는 요청은 `400`, 64 KiB를 넘는 본문은 `413`입니다. 알 수 없는 필드는 무시하므로, 여기에 `paths`를 넣어도 삭제 대상은 줄지 않습니다. 지정한 디렉토리만 삭제하려면 아래 경로를 사용하세요.

### `POST /api/orphans/delete-listed`

나열한 경로만 삭제합니다. 대시보드의 **Delete Selected**와 **Clean Up**이 모두 이 경로를 사용합니다.

```json
{"dryRun": false, "requestId": "9f2c1b7a4d8e4f0a9c3b5d6e7f801234", "paths": ["/export/team-a/old-claim"]}
```

- `requestId`(필수): `A-Z`, `a-z`, `0-9`, `_`, `-`로 된 16~64자. 삭제할 때마다 새 값을 씁니다.
- `paths`(필수): 문자열 배열. 최대 10000개이며 각 문자열은 4096바이트 이하입니다. 빈 배열은 아무것도 삭제하지 않습니다.
- `dryRun`: 기본값은 `true`.

서버는 한 번 스캔하고, 그 스캔에서 유예 기간이 지난 고아로 보고된 경로만 삭제합니다. `results`에는 처음 나열한 순서대로 서로 다른 경로별 결과가 담깁니다. 반복된 경로는 한 번만 처리하고 한 번만 보고합니다.

```json
{"scanned": 12, "orphaned": 2, "eligible": 1, "skipped": 1, "cleaned": 1,
 "results": [{"path": "/export/team-a/old-claim", "code": "deleted"}]}
```

| `code` | 의미 |
|--------|------|
| `deleted` | 삭제함 |
| `would_delete` | 삭제 대상 (`dryRun` true) |
| `not_found` | 서버의 고아 스캔에 없음. 이미 삭제되었을 수 있음 |
| `grace_period` | 아직 유예 기간 중 |
| `failed` | 삭제 실패. `error`에 이유가 담김. 디렉토리가 일부만 삭제되었을 수 있음 |

**반복 요청.** 이미 받은 `requestId`의 요청에는 첫 요청의 응답을 그대로 돌려주고 더 삭제하지 않습니다. 첫 요청이 실행 중이면 끝날 때까지 기다립니다. 연결이 끊기면 브라우저가 POST를 스스로 다시 보낼 수 있는데, 이를 위한 동작입니다. `paths`, 그 순서, `dryRun`이 첫 요청과 다른 반복 요청은 `"code": "request_id_reused"`와 함께 `422`를 받으며 아무것도 삭제하지 않습니다. 실행 중인 요청을 기다리는 반복 요청은 최대 4개이고, 그 이상은 `"code": "run_in_progress"`와 함께 `429`를 받습니다(실행은 아직 삭제 중일 수 있습니다). 요청 본문은 동시에 2개까지만 읽으며, 그 이상은 최대 5초 기다린 뒤 `"code": "too_many_requests"`와 함께 `429`를 받습니다. 기록은 메모리에만 있으며, 실행 중인 것을 포함해 최근 32회 실행과 합계 16 MiB 이하의 응답을 최대 5분 동안 보관하고, 복제본 사이에 공유하거나 재시작 후에 유지하지 않습니다. 32개가 실행 중이면 새 `requestId`는 `"code": "too_many_runs"`와 함께 `429`를 받으며 아무것도 삭제하지 않습니다. 16 MiB를 넘는 응답은 한 번만 전부 보내고, 반복 요청에는 `results` 대신 `"code": "result_too_large"`, `cleaned`, `notDeleted`를 `200`으로 돌려주며 아무것도 삭제하지 않습니다.

**오류.** `requestId`나 `paths`가 없거나 형식이 틀리거나 JSON이 잘못되거나 본문이 올바른 UTF-8이 아니면 `400`, 디렉토리를 명확히 가리킬 수 없는 대체 문자 U+FFFD가 포함된 경로도 `400`(`/api/orphans/delete`에도 적용), 4096바이트를 넘는 경로는 `400`, 10000개를 넘는 경로(메시지에 보낸 개수와 한도를 알려 줍니다)나 4 MiB를 넘는 본문은 `413`입니다. 스캔이 실패하면(예: PV 목록 조회 실패) `"code": "scan_failed"`와 함께 `500`이며 아무것도 삭제하지 않습니다. 정리 활성화, 시뮬레이션 모드, HA 대기, 인증, 교차 출처 검사는 `/api/orphans/cleanup`과 같습니다.

**한계.** 유예 기간은 실행을 시작할 때의 한 번의 스캔으로 판단합니다. 긴 실행 도중에 삭제 후 다시 만들어진 디렉토리는 새 유예 기간 없이 삭제될 수 있습니다.

**이전 버전 에이전트.** 이 경로가 없는 에이전트는 대시보드 페이지(`200`, `text/html`)로 응답하며 아무것도 삭제하지 않습니다. 대시보드는 지원하지 않으며 앞선 시도에서 디렉토리가 이미 삭제되었을 수 있다고 알리므로, 페이지를 새로 고치거나 에이전트를 업그레이드하세요.

`GET /api/orphans`, `POST /api/orphans/scan`, `POST /api/orphans/delete`는 스캔이 실패하면 빈 목록이나 `orphan not found` 대신 `500`과 `{"error": ...}`를 돌려줍니다.

---

## 키보드 단축키

| 키 | 동작 |
|----|------|
| `R` | 데이터 새로고침 |
| `1-5` | 탭 전환 |
| `/` | 검색창 포커스 |
| `?` | 단축키 목록 열기/닫기 (`Esc`로 닫기) |

*참고: Cmd, Ctrl, Alt와 함께 누른 키는 브라우저가 처리합니다. 입력창(input, textarea)이나 선택박스(select) 내부에 포커스가 들어가 있는 상태에서는 키보드 단축키가 자동으로 비활성화됩니다.*

---

## 문제 해결

### 탭이 보이지 않는 경우

탭은 활성화된 기능에 따라 표시됩니다:

| 탭 | 필요한 플래그 |
|----|---------------|
| Audit | `--enable-audit` |
| Orphans | `--enable-auto-cleanup` |
| Trends | `--enable-history` |
| Policies | `--enable-policy` |

### 쿼터 목록이 비어 있는 경우

1. NFS 경로가 올바르게 마운트되었는지 확인
2. 파일시스템에 프로젝트 쿼터가 활성화되었는지 확인
3. 에이전트 로그 확인: `kubectl logs -n nfs-quota-agent daemonset/nfs-quota-agent`

### 삭제 버튼이 보이지 않는 경우

고아 삭제에 필요한 조건:
- `--enable-auto-cleanup`
- `--cleanup-dry-run=false` (Live 모드)
