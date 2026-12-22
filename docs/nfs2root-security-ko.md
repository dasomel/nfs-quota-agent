# NFS2ROOT (CVE-2026-99362) 호스트 보안 사전 점검

## 범위

NFS2ROOT은 Linux 커널 내장 NFS 서버(nfsd)의 경계 밖 쓰기 취약점이며, NFSv4.1/4.2의 `SEQUENCE` 처리에서 인증 없이 도달할 수 있습니다. Quota 컨트롤러나 파일시스템 프로젝트 쿼타의 취약점은 아닙니다. 이 유틸리티는 읽기 전용이며 NFS 설정, 서비스, 커널 모듈, 방화벽을 변경하지 않고 커널을 패치하지도 않습니다.

## 빌드 및 실행

실제 NFS 서버 호스트에서 실행합니다.

    go build -o nfs-quota-security-check ./cmd/nfs-quota-security-check
    sudo ./nfs-quota-security-check
    sudo ./nfs-quota-security-check --json

커널 릴리스, 모듈 목록, `/proc/fs/nfsd/versions`, PID 1 네트워크 네임스페이스의 TCP 리스너 테이블(`/proc/1/net/tcp`, `tcp6`)을 읽습니다. 컨테이너에서는 호스트 procfs를 읽기 전용으로 마운트하고 `--proc-root`로 지정합니다.

nfsd 상태는 네트워크 네임스페이스마다 따로 관리됩니다. 결과는 읽은 `versions` 파일과 PID 1이 속한 네임스페이스에만 해당하며, 파드 등 다른 네임스페이스에서 시작한 커널 NFS 서버는 탐지하지 못합니다.

## 결과 해석

| 결과 | 의미 |
|---|---|
| `NFSV4_MINOR_ENABLED` (high) | nfsd 설정에서 NFSv4.1 또는 4.2가 켜져 있습니다. 서버가 실행 중이라는 증거도, 커널이 패치되지 않았다는 증거도 아닙니다. |
| `NFSD_STATE_UNKNOWN`, `NFSD_MODULE_UNKNOWN`, `TCP2049_UNKNOWN`, `KERNEL_RELEASE_UNKNOWN` | 데이터가 없거나, 읽을 수 없거나, 인식할 수 없는 형식입니다. 안전이 아니라 미확인으로 취급합니다. |
| `TCP2049_LISTENING` (info) | 로컬에서 TCP/2049를 리스닝합니다. 외부에서 접근 가능한지는 알 수 없습니다. |
| `NO_INDICATOR` (info) | 모든 데이터를 읽었고, 두 버전 모두 꺼져 있으며, 점검한 네임스페이스에서 TCP/2049를 리스닝하지 않습니다. 패치 여부를 확인한 것은 아닙니다. |

종료 코드는 점검 결과를 반영하지 않으므로 출력이나 JSON을 확인합니다.

## 운영자 대응

1. 설치된 커널 패키지를 배포판의 CVE-2026-99362 보안 권고와 대조합니다. 배포판은 수정을 backport하므로 `uname -r`만으로 패치 여부를 판단할 수 없습니다.
2. 패치 전까지 방화벽, ACL, 보안 그룹으로 TCP/2049 접근을 신뢰하는 클라이언트/스토리지 네트워크로 제한합니다. `/etc/exports`의 클라이언트 제한에 의존하지 않습니다. CNA 레코드에 따르면 취약한 연산은 export 접근 검사 없이 실행됩니다.
3. NFSv4.1/4.2가 필요하지 않다면 클라이언트 호환성을 먼저 확인한 뒤 배포판이 지원하는 절차로 비활성화를 검토합니다. 사용하지 않는 NFS 서버는 중지합니다.
4. 배포판의 커널 업데이트를 설치하고 권고에 따라 재부팅합니다.
5. 진단을 재실행하고 NFS 클라이언트, export, quota reconciliation, 스토리지 워크로드를 테스트합니다.

같은 backport 문제 때문에 취약 커널 버전 목록은 도구에 넣지 않습니다.

## 참고 자료

- [CVE 레코드 (커널 CNA)](https://cveawg.mitre.org/api/cve/CVE-2026-99362)
- [Red Hat 보안 데이터](https://access.redhat.com/hydra/rest/securitydata/cve/CVE-2026-99362.json)
- [Debian 보안 트래커](https://security-tracker.debian.org/tracker/CVE-2026-99362)
