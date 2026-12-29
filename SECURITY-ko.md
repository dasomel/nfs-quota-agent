# 보안 정책 (Security Policy)

[English](SECURITY.md) | 한국어

## 지원 대상 버전

| 버전 | 지원 여부 |
| ---- | -------- |
| v0.x | :white_check_mark: |

보안 수정은 최신 릴리스를 사용하십시오. v0.5.1(2026-11-09)은 보안 전용 릴리스로 `golang.org/x/net` v0.62.0, Go 컨테이너 빌더 1.27.3, Alpine 베이스 갱신을 포함합니다. v0.6.0(2026-11-13)은 표준 라이브러리 CVE-2026-97054 대응을 위해 Go 빌더 1.27.4를 사용합니다. v0.7.0(2026-12-23)은 Go 빌더 1.27.5와 `golang.org/x/net` v0.64.0을 사용하고, 클러스터의 PV로 식별할 수 있는 사용 중인 볼륨의 데이터를 고아 디렉터리 정리가 지우지 않도록 고쳤으며(한계는 `docs/feature-guide_ko.md` 참고), 대시보드 API에 bearer 토큰을 요구할 수 있습니다. v0.7.1(2026-12-28)은 Go 빌더 1.27.5와 `golang.org/x/net` v0.64.0을 그대로 사용하고, 경로가 export를 벗어나거나 디렉토리가 다른 볼륨의 디렉토리를 포함하는 PV에는 쿼터를 적용하지 않으며, 히스토리 파일을 스트림으로 읽어 히스토리를 켠 업그레이드가 차트 기본 메모리 제한을 넘지 않게 합니다. v0.7.2(2026-12-29)는 Go 빌더 1.27.5와 `golang.org/x/net` v0.64.0을 그대로 사용하고, 다른 프로젝트의 리밋이 적용된 디렉토리를 옮기기 전에 데이터를 확인하며, `QuotaPolicy`를 읽을 수 없는 동안 다른 프로젝트의 리밋을 볼륨에 적용하지 않고, 데이터보다 작은 크기는 리밋이 적용 중인 곳에서만 거부하며(예외는 `docs/integration-contract.md` 참고) 그 밖에는 리밋을 설정합니다. 이 버전은 컨테이너 빌더 기준이며 릴리스 바이너리의 도구 체인은 provenance에 별도로 기록됩니다.

## 보안 모델 및 권한 (Security Model)

`nfs-quota-agent`는 마운트된 NFS 볼륨의 사용량을 측정(`quotactl`, `xfs_quota` 등)하고 쿼터를 적용하기 위해 노드 데몬 권한으로 실행됩니다.

- 에이전트 엔드포인트는 mTLS 또는 Kubernetes RBAC 인증 하에 보호되어야 합니다.
- 쿼터 조정 요청은 경로 탐색(path traversal) 공격을 방지하기 위해 볼륨 경계를 철저히 검증해야 합니다.
- 일반 텍스트 인증 정보나 볼륨 시크릿을 로그에 절대 노출하지 않습니다.

## 취약점 보고 절차 (Reporting a Vulnerability)

보안 취약점은 공개 GitHub Issue로 등록하지 마시고, GitHub Private Vulnerability Reporting 또는 관리자 이메일을 통해 비공개로 보고해 주십시오. 48시간 이내에 접수 확인 및 조치 계획을 안내합니다.

참조: [OpenForge Security Standard](https://github.com/dasomel/openforge/blob/main/docs/security.md)
