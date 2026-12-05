# NFS2ROOT (CVE-2026-99362) 호스트 보안 사전 점검

## 범위

NFS2ROOT은 Linux 커널 내장 NFS 서버(nfsd)의 취약점으로 보고되었습니다. Go Quota reconciliation이나 파일시스템 프로젝트 쿼타 구현 자체의 취약점은 아닙니다. 이 유틸리티는 읽기 전용이며 NFS 설정, 서비스, 커널, 방화벽을 변경하지 않습니다.

## 빌드 및 실행

실제 NFS 서버 호스트에서 실행합니다.

    go build -o nfs-quota-security-check ./cmd/nfs-quota-security-check
    sudo ./nfs-quota-security-check
    sudo ./nfs-quota-security-check --json

커널 릴리스, procfs 모듈 상태, /proc/fs/nfsd/versions, /proc/net/tcp 및 tcp6을 확인합니다. procfs 정보를 읽지 못하면 안전으로 간주하지 않고 unknown으로 표시합니다. 컨테이너에서는 호스트 procfs를 읽기 전용으로 마운트하고 --proc-root로 지정해야 합니다.

## 운영자 대응

1. 설치된 커널 패키지를 배포판의 CVE-2026-99362 보안 권고 및 수정 패키지 목록과 대조합니다. 배포판은 보안 수정을 backport할 수 있으므로 uname -r만으로 패치 여부를 판단하지 않습니다.
2. 패치 전까지 TCP/2049 접근을 허가된 NFS 클라이언트/스토리지 네트워크로 제한합니다. 로컬 리스닝만으로 인터넷 노출 여부를 판단할 수 없으므로 라우팅, ACL, 보안 그룹, 방화벽 정책을 별도로 확인합니다.
3. NFSv4.1/4.2가 필요하지 않다면 배포판이 지원하는 절차로 비활성화를 검토하고 클라이언트 호환성을 검증합니다.
4. 배포판 권고에 따라 커널 업데이트 및 필요한 재부팅을 수행합니다.
5. 진단을 재실행하고 NFS 클라이언트, export, quota reconciliation, 스토리지 워크로드 회귀 테스트를 수행합니다.

취약 커널 버전 목록을 코드에 고정하지 않습니다. 배포판별 backport 때문에 버전 문자열만으로 패치 여부를 판단할 수 없습니다.
