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

## 빠른 시작

기존 NFS export에서 시작해 한도 초과 쓰기가 거부되는 것까지 확인합니다. 예시는 export 디렉토리 `/srv/nfs/k8s`를 사용합니다. 사용자 환경의 경로로 바꾸십시오.

### 시작하기 전에 (NFS 서버 노드에서)

- [ ] NFS 서버가 Kubernetes 클러스터(v1.29+)의 노드이고, `kubectl`과 OCI를 지원하는 버전의 Helm이 있습니다. 클라이언트 노드는 NFS를 마운트할 수 있습니다.
- [ ] export가 XFS, ext4 또는 Btrfs에 있고, 파일시스템이 프로젝트 쿼타를 강제합니다 (Btrfs: 쿼타 활성화):

  ```bash
  findmnt -T /srv/nfs/k8s -o TARGET,FSTYPE,OPTIONS
  # XFS / ext4: 기대 출력 "Enforcement: ON". 에이전트가 이 확인에 xfs_quota를 쓰므로
  # ext4에도 필요합니다 (Debian/Ubuntu 패키지: xfsprogs)
  sudo xfs_quota -x -f -c 'state -p' "$(findmnt -no TARGET -T /srv/nfs/k8s)"
  # Btrfs: 명령이 성공해야 합니다
  sudo btrfs qgroup show /srv/nfs/k8s
  ```

  아니라면 [프로젝트 쿼타 활성화](#프로젝트-쿼타-활성화)를 참고하십시오.
- [ ] 디렉토리가 export되어 있고 `root_squash`(기본값)입니다 ([ext4 보안 참고](#ext4-파일시스템)):

  ```bash
  sudo exportfs -v
  ```

  export에 `fsid=0`이 있으면 그 디렉토리가 NFSv4 pseudo-root가 됩니다. NFSv4 클라이언트는 서버 경로가 아니라 그 기준의 상대 경로를 보므로, PV 경로는 클라이언트가 마운트할 수 있는 경로여야 합니다.

- [ ] 노드에 레이블이 있습니다:

  ```bash
  kubectl label node <nfs-server-node> nfs-server=true
  kubectl get nodes -l nfs-server=true
  ```

### 1. 배포된 차트로 설치

```bash
kubectl create namespace nfs-quota-agent
kubectl label namespace nfs-quota-agent pod-security.kubernetes.io/enforce=privileged

helm install nfs-quota-agent oci://ghcr.io/dasomel/charts/nfs-quota-agent \
  --version 0.7.2 \
  --namespace nfs-quota-agent \
  --set config.nfsServerPath=/srv/nfs/k8s \
  --set nfsExport.hostPath=/srv/nfs/k8s \
  --set config.processAllNFS=true

kubectl -n nfs-quota-agent rollout status daemonset/nfs-quota-agent --timeout=180s
```

`config.nfsServerPath`는 PV가 가리키는 서버 경로입니다. `nfsExport.hostPath`는 노드에 있는 같은 디렉토리입니다. `config.processAllNFS=true`는 아래 테스트처럼 직접 작성한 NFS PV도 처리합니다. 이 설정은 클러스터의 모든 NFS PV를 처리하게 합니다. csi-driver-nfs 볼륨만 쓴다면 생략할 수 있습니다.

### 2. 쿼타 강제 확인

NFS 서버에서 버려도 되는 디렉토리를 만듭니다:

```bash
sudo mkdir /srv/nfs/k8s/quota-test     # Btrfs: sudo btrfs subvolume create /srv/nfs/k8s/quota-test
sudo chmod 0777 /srv/nfs/k8s/quota-test
```

100 MiB PV, PVC, 비-root 파드를 만듭니다. `<nfs-server-ip>`를 바꾸십시오:

```bash
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: PersistentVolume
metadata:
  name: quota-test
spec:
  capacity:
    storage: 100Mi
  accessModes: [ReadWriteMany]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  mountOptions: [nfsvers=4.1]
  nfs:
    server: <nfs-server-ip>
    path: /srv/nfs/k8s/quota-test
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: quota-test
  namespace: default
spec:
  accessModes: [ReadWriteMany]
  storageClassName: ""
  volumeName: quota-test
  resources:
    requests:
      storage: 100Mi
---
apiVersion: v1
kind: Pod
metadata:
  name: quota-test
  namespace: default
spec:
  restartPolicy: Never
  securityContext:
    runAsUser: 65534
    runAsGroup: 65534
    runAsNonRoot: true
  containers:
    - name: writer
      image: busybox:1.36
      command: ["sleep", "3600"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: quota-test
EOF
kubectl wait --for=condition=Ready pod/quota-test --timeout=120s
```

동기화 주기(기본 30초) 안에 PV에 다음이 표시됩니다:

```bash
kubectl get pv quota-test -o jsonpath='{.metadata.annotations.nfs\.io/quota-status}{"\n"}'
# applied
kubectl get pv quota-test -o jsonpath='{.metadata.annotations.nfs\.io/enforced-limit-bytes}{"\n"}'
# 104857600
```

한도보다 많이 씁니다. 쓰기가 실패해야 합니다:

```bash
kubectl exec quota-test -- dd if=/dev/zero of=/data/over-limit bs=1M count=200
# XFS:          No space left on device
# ext4 / Btrfs: Disk quota exceeded
```

테스트 오브젝트를 지웁니다. XFS와 ext4에서는 테스트 리밋과 `/etc/projects`, `/etc/projid` 항목이 호스트에 남으므로, 아래 `kubectl delete` 후에 [제거하십시오](#빠른-시작-테스트-볼륨의-리밋-제거). Btrfs는 이런 항목을 만들지 않으며, 서브볼륨을 삭제하면 테스트 볼륨이 제거됩니다.

```bash
kubectl delete pod/quota-test pvc/quota-test pv/quota-test
sudo rm -rf /srv/nfs/k8s/quota-test     # Btrfs: sudo btrfs subvolume delete /srv/nfs/k8s/quota-test
```

### Ready가 되지 않으면

`/ready`(메트릭 포트 9090, 준비되면 `200`, 아니면 `503`)의 본문에 이유가 있습니다. Ready가 아닌 파드는 Service 트래픽을 받지 않으므로 파드로 직접 포워딩합니다:

```bash
POD=$(kubectl -n nfs-quota-agent get pod -l app.kubernetes.io/name=nfs-quota-agent -o jsonpath='{.items[0].metadata.name}')
kubectl -n nfs-quota-agent port-forward "pod/$POD" 9090:9090 &
curl -i http://localhost:9090/ready

kubectl -n nfs-quota-agent logs "$POD"                 # 재시작 중이면 --previous 추가
kubectl -n nfs-quota-agent describe daemonset nfs-quota-agent   # 파드가 아예 없을 때
kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.nfs\.io/quota-status}{"\t"}{.metadata.annotations.nfs\.io/quota-status-reason}{"\n"}{end}'
```

`failed` PV는 `nfs.io/quota-status-reason`에 고정된 원인 값을 가집니다(예: `LimitsNotEnforced`). [원인 목록](docs/integration-contract.md#reasons-for-failed)(영문)과 [문제 해결](#문제-해결)을 참고하십시오.

원인이 한도 미강제라면 에이전트가 실행 중인 상태에서 마운트만 고쳐서는 해결되지 않습니다. 파드가 export의 마운트를 따로 잡고 있기 때문입니다. [에이전트를 먼저 중지](#에이전트를-먼저-중지) 절차대로 중지하고 다시 마운트한 뒤 에이전트를 시작하십시오.

### 호스트 점검

`doctor`는 이 호스트와 설정으로 쿼타를 강제할 수 있는지, 안 된다면 어떻게 고치는지 알려 줍니다. 파일시스템 종류, 리밋 강제 여부, 쿼타 도구, ext4 커널 모듈, btrfs 서브볼륨, export 옵션, 기준 경로와 서버 경로, 매핑 파일, 노드 레이블, 그리고 `run`이 검증하는 API 한도·주기 값을 확인합니다. 설치 전후에 모두 쓸 수 있고 아무것도 바꾸지 않습니다. 에이전트 파드에서는 DaemonSet의 인자를 그대로 넘깁니다(아래는 차트 기본값이며, `doctor`가 쓰지 않는 `run` 플래그는 stderr에 나열합니다). 기준 경로는 절대 경로여야 합니다.

```bash
kubectl -n nfs-quota-agent exec daemonset/nfs-quota-agent -- /nfs-quota-agent doctor \
  --nfs-base-path=/export --nfs-server-path=/data --provisioner-name=nfs.csi.k8s.io
```

NFS 서버 노드에서는 `make build-linux`로 만든 바이너리를 사용합니다(이때 기준 경로는 export 디렉토리 자체입니다).

```bash
sudo ./nfs-quota-agent-linux-amd64 doctor --nfs-base-path=/data --nfs-server-path=/data \
  --provisioner-name=nfs.csi.k8s.io --kubeconfig="$HOME/.kube/config"
```

각 항목은 `ok`, `warn`, `fail`, `skipped` 중 하나이며, `--format=json`은 같은 내용을 문서 하나로 출력합니다. 종료 코드는 실패한 항목이 없으면 `0`, 하나라도 있으면 `1`, 사용법 오류는 `2`입니다. `skipped`는 확인하지 못했다는 뜻입니다. 파드에서는 서버의 export 테이블과 자기 노드 이름을 볼 수 없어, 해당 항목은 대신 실행할 명령을 알려 줍니다. 노드에서 실행하면 매핑 파일의 경로가 파드 기준(`/export/...`)이라 `doctor`가 기준 경로 밖이라고 보고합니다.

NFS 서버가 여러 대이면 다른 서버의 PV는 이 호스트에 디렉토리가 없습니다. 따라서 PV들이 둘 이상의 서버를 가리키면 `server-path`는 `fail` 없이 `warn`만 내고, 서버별 PV 수를 함께 보여 줍니다. 서버가 하나면 마지막 경로 요소로 매핑되거나 디렉토리가 없는 볼륨이 절반을 넘고 두 개 이상일 때만 `fail`입니다.

active/standby 구성에서는 에이전트에 주는 `--ha-active-file`을 그대로 넘겨야 합니다. 넘기지 않으면 `doctor`가 standby의 파일시스템에 강제 여부를 묻고, 그곳의 읽기 전용 마운트는 `fail`로 보고됩니다. 넘겼고 파일이 없으면 `enforcement`는 `skipped`이며 다른 항목은 그대로 확인합니다.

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

**지원하지 않음** (쿼타가 강제되지 않거나 에이전트가 거부함):

- XFS, ext4, Btrfs 이외의 파일시스템(예: ZFS, 다른 NFS 마운트를 백엔드로 하는 export). 에이전트는 `unsupported filesystem type`으로 중지합니다.
- 서브볼륨이 아닌 일반 디렉토리인 Btrfs 대상.
- `no_root_squash`에서 root가 쓰는 ext4 (아래 보안 참고).
- `quota_tree` / `quota_v2` 커널 모듈이 없는 ext4 호스트.
- NFS 서버 노드에서 privileged가 아닌 에이전트.

**구현되었지만 검증되지 않음** (근거와 전체 목록: [docs/cncf-readiness-draft.md, 7절](docs/cncf-readiness-draft.md#7-unsupported-and-unverified-combinations)):

- ext4 또는 Btrfs의 NFS-Ganesha. XFS에서만 검증되었고, 커널 NFS 서버는 세 파일시스템 모두에서 검증되었습니다.
- kind와 k3s 이외의 Kubernetes 배포판(kubeadm, OpenShift, 관리형 서비스).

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

`quota_tree`와 `quota_v2` 커널 모듈도 필요하며, 최소 설치·클라우드 커널에는 없을 수 있습니다. 모듈이 없으면 `prjquota` 마운트가 실패하고 커널 로그에 `ext4_enable_quotas: Failed to enable quota tracking (type=0, err=-3, ino=...)`가 남습니다. 파일시스템이 손상된 것은 아닙니다. 마운트 전에 확인하십시오:

```bash
modinfo quota_tree && modinfo quota_v2    # 둘 다 있어야 합니다
sudo modprobe -a quota_tree quota_v2      # -a: quota_v2를 파라미터가 아닌 모듈로 함께 로드
```

Ubuntu에서 `modinfo`가 모듈을 찾지 못하면 `linux-modules-extra-$(uname -r)`를 설치하십시오. 모듈이 기본 `linux-modules` 패키지에 있는 커널(`linux-azure-7.0`)에는 `-extra` 패키지가 없습니다.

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

가장 짧은 경로는 [빠른 시작](#빠른-시작)입니다. 여기서는 다른 선택지를 설명합니다. 차트는 `oci://ghcr.io/dasomel/charts/nfs-quota-agent`, 이미지는 `ghcr.io/dasomel/nfs-quota-agent`입니다. 직접 빌드한 이미지를 쓰려면 [개발](#자체-이미지-빌드-및-푸시)을 참고하십시오.

### 사용자 values로 설치

```bash
kubectl label node <nfs-server-node> nfs-server=true

helm show values oci://ghcr.io/dasomel/charts/nfs-quota-agent --version 0.7.2 > my-values.yaml
helm install nfs-quota-agent oci://ghcr.io/dasomel/charts/nfs-quota-agent \
  --version 0.7.2 \
  --namespace nfs-quota-agent \
  --create-namespace \
  -f my-values.yaml
```

네임스페이스는 `privileged` Pod Security Standard를 허용해야 합니다([이유](docs/security.md)).

#### values 검증

`helm install`, `upgrade`, `lint`, `template`은 차트의 `values.schema.json`으로 values를 검사하며, 거부할 때는 키를 알려 줍니다. 검사 항목:

- 값의 타입(섹션과 어노테이션/라벨 맵은 맵, 목록은 목록);
- 기간: `config.syncInterval`, `cleanup.interval`, `history.interval`은 양수 Go duration(`30s`, `1.5m`, `1h30m`, `d`는 불가). `cleanup.gracePeriod`, `history.retention`은 `0`과 음수도 가능;
- 경로: `nfsExport.hostPath`, `state.hostPath`, `audit.hostPath`는 절대 경로. `config.nfsBasePath`, `state.path`, `audit.logPath`, `history.path`는 비어 있으면 안 됨;
- `config.metricsAddr`, `webUI.addr`은 `host:port` 또는 `:port`. `config.metricsAddr`은 비울 수 있으며(`false`, `0`, `null`도 동일), 이 경우 메트릭 endpoint, `/ready`, **probe 3개 모두**(멈춘 에이전트가 재시작되지 않음), 사용량 샘플링, 사용량 Event가 꺼짐. `metrics.serviceMonitor.enabled`, `metrics.prometheusRule.enabled`와는 함께 쓸 수 없으며 렌더가 중단됨;
- `image.repository`, `image.tag`(문자열), `image.pullPolicy`, `service.type`, `updateStrategy.type`, 서비스 포트, probe 시간 값, `kubeAPI.qps` / `burst`.

타입은 항상 검사합니다. 단일 값 자리에 맵이나 목록을 주거나 그 반대면, 꺼진 기능이라도 거부합니다. 다음 설정의 형식과 허용 값은 해당 기능이 켜져 있을 때만 검사합니다: `webUI.addr`, `audit.hostPath`, `audit.logPath`, `cleanup.interval` / `gracePeriod` / `dryRun`, `history.path` / `interval` / `retention`, `quotaPolicy.singleWriter`, `service.type` / `port`, `service.uiPort`(`webUI.enabled`도 필요), `metrics.serviceMonitor.honorLabels`, `networkPolicy.egress.enabled`, `probes.*` 설정(`config.metricsAddr`이 있을 때만. 시간 값은 그 probe가 켜져 있을 때만).

거부 대상은 원래부터 실패하던 값입니다. 예외는 렌더는 되던 타입 오류입니다: 단일 값이나 on/off 키에 준 `[]`, `{}`, 그리고 서비스 포트의 `+9090`, `0x2382`, `" 9090"`, 프로브 주기의 `+5`, `0x0A`, 주소의 `:09090`, 따옴표가 값에 들어간 경로(`--set-string 'nfsExport.hostPath="/data"'`) 같은 특이한 표기입니다. 값을 그대로 쓰십시오. **알 수 없는 키는 거부하지 않으므로** 오타가 난 키는 여전히 조용히 무시됩니다. `config.nfsBasePath`, `config.nfsServerPath`, `nfsExport.hostPath`가 서로 또는 서버와 맞는지는 검사하지 않습니다.

### 이미지 서명 검증

```bash
docker buildx imagetools inspect ghcr.io/dasomel/nfs-quota-agent:0.7.2     # Digest를 확인
cosign verify \
  --certificate-identity-regexp '^https://github.com/dasomel/nfs-quota-agent/\.github/workflows/release\.yaml@refs/tags/v0\.7\.2$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/dasomel/nfs-quota-agent@<digest>
```

### 업그레이드

Helm은 차트의 `crds/` 디렉토리를 최초 설치 때만 설치합니다. `helm upgrade`는 갱신하지 않으므로 CRD를 먼저 직접 적용하십시오. CRD는 v0.6.0과 v0.7.0 사이에 바뀌었고, v0.7.1에서는 필드 설명만 바뀌었으며, v0.7.2에서는 바뀌지 않았습니다. values는 파일로 보관해 다시 전달하십시오.

```bash
# 1. CRD
helm show crds oci://ghcr.io/dasomel/charts/nfs-quota-agent --version <new-version> | kubectl apply -f -
# 2. 릴리스
helm upgrade nfs-quota-agent oci://ghcr.io/dasomel/charts/nfs-quota-agent \
  --version <new-version> \
  --namespace nfs-quota-agent \
  -f my-values.yaml
kubectl -n nfs-quota-agent rollout status daemonset/nfs-quota-agent
```

- v0.7.0부터, 리밋을 강제하지 않는 파일시스템의 에이전트는 Ready가 아니며 해당 PV는 원인 `LimitsNotEnforced`로 `failed`가 됩니다. 업그레이드 전에 강제 여부를 확인하십시오([방법](#리밋이-강제되는지-확인)). `probes.readiness.enabled=false`는 readiness probe만 제거합니다. PV는 계속 `failed`입니다.
- v0.7.1부터는 PV 경로가 어디를 가리키는지 확인합니다. export 전체를 가리키는 PV에는 더 이상 쿼터를 적용하지 않으며, 경로에 `..`가 있거나 export 아래에 심볼릭 링크가 있는 PV(볼륨 디렉토리 자체가 링크인 경우 포함)도 마찬가지입니다. 해당 PV는 원인 `UnsafePath`로 `failed`가 됩니다. `config.nfsServerPath`와 문자열 앞부분만 같은 경로(`/data`에 대한 `/data-other/...`)는 이제 그 밖의 다른 경로처럼 마지막 요소로 매핑됩니다. 이전에 설정한 리밋과 매핑은 남습니다([목록 확인 방법](#에이전트의-모든-리밋-제거-xfs와-ext4)). `cleanup`이 예전 접두사 매칭으로 만든 매핑을 고아로 보고할 수 있으므로 dry-run 결과를 먼저 확인하십시오.
- v0.7.1부터는 다른 PV의 디렉토리를 포함하는 PV(예: 볼륨이 `<export>/team/...`에 있는데 `<export>/team`을 가리키는 PV)와, `config.nfsServerPath` 밖의 경로가 basename 매핑으로 다른 PV가 직접 지정한 디렉토리 자체나 그 상위에 놓이는 PV에 쿼터를 적용하지 않습니다. 해당 PV는 원인 `PathOverlap`으로 `failed`가 됩니다. 이전 버전이 그런 PV에 설정한 리밋은 남고, XFS / ext4에서는 디렉토리의 프로젝트 ID와 매핑 줄도 남으므로 직접 제거해야 합니다([XFS / ext4](#에이전트의-모든-리밋-제거-xfs와-ext4), [Btrfs](#btrfs의-리밋-제거)).
- v0.7.1부터는 경보 시간을 `config.syncInterval`에서 계산합니다. `metrics.prometheusRule.enabled=true`인 경우, 정수 h/m/s로 쓰지 않은 값(`1.5m`, `500ms`)은 이제 렌더에 실패합니다. `90s`처럼 쓰거나 `metrics.prometheusRule.syncStaleSeconds`를 설정하십시오.
- v0.7.1부터는 `nfs_quota_used_bytes`, `nfs_quota_limit_bytes`, `nfs_quota_used_percent`에 `pv`, `pvc`, `namespace` 라벨을 추가합니다. 제거되는 라벨이나 메트릭은 없지만 Prometheus에는 새 시계열이므로, 업그레이드 시점에 이력이 나뉘고 대기 중인 `for:` 타이머가 다시 시작됩니다. 차트의 ServiceMonitor를 쓰면 claim이 있는 볼륨 시계열의 `namespace`가 에이전트의 것에서 claim의 것으로 바뀌므로, 이를 선택 조건으로 쓰는 쿼리, 대시보드, Alertmanager 라우트를 확인하십시오. 어느 PV도 지정하지 않고 basename이 같은 디렉토리들은 시계열 하나로 대표됩니다. 리밋이 있는 것, 그다음 사용률, 사용 바이트, 경로 순서로 고릅니다([자세히](#prometheus-메트릭)).
- v0.7.1부터는 사용량을 scrape마다 수집하지 않고 `config.syncInterval`마다 백그라운드에서 한 번 수집합니다. 이전에는 scrape할 때만 수집했지만 이제는 scrape 여부와 관계없이 주기마다 수집합니다. 수집 1회당 명령 2개(`df`와 쿼터 리포트, 30초 주기면 시간당 240개)와 디렉토리 읽기가 실행됩니다. 시작 후 첫 샘플이 끝나기 전에는 디스크·디렉토리 사용량 시계열이 없으며, scrape는 더 이상 수집을 일으키지 않습니다([자세히](#prometheus-메트릭)). `events.enabled=true`이면 리밋에 가깝거나 도달한 볼륨에 `QuotaNearLimit`, `QuotaExceeded` Event가 새로 발행되며, 시작 직후에는 동기화 주기당 최대 50건입니다.
- v0.7.1부터는 `config.metricsAddr`이 비어 있으면(`false`, `0`, `null` 포함) 메트릭 엔드포인트를 끕니다. 그전까지 이런 설치는 probe 없이 `:9090`에서 `/metrics`, `/health`, `/ready`를 제공했습니다. 업그레이드하면 더 이상 제공하지 않으며 사용량 샘플링과 사용량 Event도 멈춥니다. 엔드포인트를 유지하려면 `config.metricsAddr=:9090`을 설정하십시오(probe도 추가됩니다). 빈 주소에 `metrics.serviceMonitor.enabled`나 `metrics.prometheusRule.enabled`를 함께 쓰면 이제 렌더에 실패합니다.
- v0.7.1부터는 [values를 검증](#values-검증)하므로, 이전에는 조용히 깨져 있던 값이 있으면 `helm upgrade`가 중단됩니다: 위 항목의 기간, 경로, 주소, 포트, 숫자, 열거값 중 에이전트나 Kubernetes가 받아들이지 않는 값; `--set image.tag=306`(숫자이므로 `--set-string` 사용); `"false"` 같은 문자열을 준 on/off 키(실제로는 기능이 **켜졌습니다**); 맵에 `--set key={}`(목록으로 렌더되므로 `key=null` 사용). 이전에는 렌더되었지만 이제 거부되는 일부 값은 [values 검증](#values-검증)에 적혀 있습니다.
- v0.7.1부터는 알 수 없거나 범위를 벗어난 명령줄 값을 거부하고, `audit --format=json`의 `Found N audit entries:` 줄을 없앱니다. 값을 띄어 쓴 불리언 플래그(`--process-all-nfs true`, `--dry-run false`)는 이제 거부합니다. 이전에는 그 값을 인자로 보고 뒤의 모든 플래그를 조용히 버렸습니다. `--flag=true` / `--flag=false`로 쓰십시오. 스크립트와 unit 파일을 확인하십시오([자세히](#스크립트-사용-json-출력과-종료-코드)).
- v0.7.1부터 사용량 이력을 오래된 샘플일수록 성기게 남기는 새 형식으로 저장합니다. `history.enabled=true`인 v0.6.0과 v0.7.0은 기본값 `128Mi`에서 메모리 부족으로 종료될 수 있으며, 이 릴리스에서 해결되었습니다. 기존 파일은 읽어서 첫 스냅샷 때 변환합니다. v0.7.0은 새 파일을 읽지 못해 빈 이력으로 시작하므로, 되돌릴 가능성이 있으면 `history.json`을 먼저 복사해 두십시오([자세히](docs/feature-guide_ko.md)).
- v0.7.1부터 볼륨 안의 하위 디렉토리는 `status`, `top`, `report`, 대시보드, 메트릭, 이력에서 별도 행이 아닙니다. 디렉토리 수와 총 사용량이 줄어들 수 있습니다. 읽을 수 없는 리밋은 "쿼터 없음"이 아니라 `unknown`(JSON에서는 `null`)입니다.
- v0.7.1부터 `cleanup` 명령은 `/etc/projects`와 `/etc/projid`를 읽습니다. 이전에는 차트 설치에서 아무것도 찾지 못했지만, 이제 `--dry-run=false`는 고아로 판단한 프로젝트의 리밋과 매핑 줄을 제거합니다. 먼저 dry run(기본값)의 출력을 읽고 `--path`를 확인하십시오.
- v0.7.1부터 `metrics.prometheusRule.enabled=true`이면 경보 7개가 추가됩니다([목록](#prometheus-메트릭)). 라우팅을 확인하십시오.
- v0.7.2부터는 디렉토리의 데이터보다 작은 크기를 그 디렉토리에 리밋이 적용 중일 때에만 거부합니다(`UnsafeShrinkRejected`). [예외](docs/integration-contract.md#a-directory-under-no-limit)가 있으며, 에이전트가 시작할 때(이번 업그레이드를 포함한 모든 시작) 리밋이 없었고 그 뒤로도 없었던 디렉토리의 데이터가 그중 하나입니다. 그 밖에는 요청한 리밋을 설정하고 기존 데이터는 그대로 둡니다. 데이터가 리밋보다 많으면 쓰기가 실패합니다(ext4에서 root는 예외). 로그의 경고와 `nfs_quota_agent_usage_above_limit_total`로 알리며, Event를 켰다면 `UsageAboveLimit` Event도 발행합니다. 업그레이드 후에도 `UnsafeShrinkRejected`로 `failed`인 PV가 있는지 확인하십시오. 데이터를 지우거나 용량을 늘릴 때까지 리밋이 없을 수 있습니다.
- v0.7.2부터 XFS와 ext4에서는 다른 프로젝트 ID를 가진 디렉토리를 볼륨의 프로젝트로 옮기기 전에 확인합니다. 그 디렉토리의 다른 `Bound` PV가 그 ID로 적용되어 있으면 PV를 거부합니다. 디렉토리에 리밋이 적용 중이거나 거부가 유지되는 다른 경우에는, 데이터가 들어가지 않거나 측정할 수 없을 때에도 거부합니다.
- v0.7.2부터 XFS와 ext4에서는 디렉토리가 쿼터 리포트 행의 프로젝트 ID를 가진 경우에만 그 행을 근거로 더 작은 크기를 승인합니다. 따라서 매핑이 다른 곳을 가리키는 볼륨은 거부될 수 있습니다([자세히](docs/troubleshooting_ko.md#unsafeshrinkrejected)).
- v0.7.2부터는 `nfs.io/project-name`이 같은 `Bound` PV 두 개가 한 디렉토리에 있으면 큰 크기를 유지하고 작은 쪽 PV는 `failed`가 됩니다(XFS와 ext4). 이전에는 동기화할 때마다 두 크기를 번갈아 설정했습니다.
- v0.7.2부터는 `QuotaPolicy`를 읽을 수 없는 동안, 리포트에 나온 다른 프로젝트의 리밋을 볼륨에 적용하지 않습니다. 누구의 리밋인지 알 수 없으면 아무것도 적용하지 않습니다(`PolicyUnavailable`).
- v0.7.2부터 XFS에서는 `1G`, `10G`처럼 파일시스템 블록의 정수배가 아닌 용량이 더 이상 `failed`로 남지 않습니다. `nfs.io/enforced-limit-bytes`와 감사 로그는 요청보다 최대 한 블록 큰 값을 보일 수 있습니다.
- v0.7.2부터는 예전 매핑 줄을 넘겨받는 중의 측정 실패를 `EnforcementFailed` 대신 `UnsafeShrinkRejected`로 알립니다.
- v0.7.2부터는 에이전트가 리밋을 설정한 `Bound` 볼륨의 매핑 줄이 삭제되면 다시 씁니다. `/etc/projects`나 `/etc/projid`를 의도적으로 수정하려면 먼저 에이전트를 중지하십시오.
- v0.7.2부터 `status`와 `report`의 요약 줄은 `>90%`, `>100%` 대신 "90% or more", "100% or more"로 표시합니다. 예전 문구를 찾는 스크립트를 고치십시오.
- v0.7.2부터는 새 에이전트와 함께 v0.7.1 이하의 `cleanup`을 실행하지 마십시오. 이 명령은 [잠금](#cleanup-명령어)을 사용하지 않으며, 다시 쓰는 도중 강제 종료되어 남긴 상태는 에이전트가 다음에 시작할 때에만 처리됩니다.
- v0.7.2부터는 에이전트가 검색할 수 없는 상태 디렉토리(예: `root_squash`가 적용된 NFS에서 모드가 0700인 디렉토리)가 있으면 시작하지 않습니다. [끝나지 않은 다시 쓰기](#매핑-파일-다시-쓰기-되돌리기)가 남아 있을 수 있기 때문입니다.
- v0.7.2부터는 상태 디렉토리에 백업할 공간이 없으면 매핑 줄 삭제를 거부합니다.
- v0.7.2부터는 상태 디렉토리에 `.pending` 파일이 남아 있지 않을 때에만 롤백하십시오. 이전 릴리스는 이 파일을 읽지 않습니다([자세히](#매핑-파일-다시-쓰기-되돌리기)).
- v0.7.2부터는 에이전트가 `--nfs-base-path`, `--nfs-server-path`, `--provisioner-name`을 상태 디렉토리에 기록하고 [`cleanup`](#cleanup-명령어)이 그 값을 씁니다. 에이전트가 설정을 기록하지 않았다면(이전 에이전트, 비어 있거나 다른 `--state-dir`. Btrfs는 해당 없음) `--path` 없는 실제 삭제 실행은 거부합니다. 기록과 다른 플래그도 거부합니다. 에이전트의 값을 그대로 주던 스크립트는 바꿀 필요가 없습니다. 롤백한 뒤에는 상태 디렉토리의 `agent-settings.json`을 삭제하십시오. 이전 에이전트는 이 파일을 갱신하지 않습니다.
- v0.4.0 이전 릴리스(`Deployment`로 실행)에서 업그레이드하면, Helm이 `Deployment`를 삭제하고 `DaemonSet`(`nodeSelector`에 맞는 노드당 파드 1개)을 만듭니다. 롤링 업데이트가 아닙니다.

### 삭제

```bash
helm uninstall nfs-quota-agent -n nfs-quota-agent
```

삭제는 에이전트를 중지할 뿐입니다. 에이전트는 종료할 때 호스트나 PV에서 아무것도 지우지 않으므로 **모든 리밋은 계속 강제됩니다**. 대개는 이것이 원하는 동작입니다. PV를 삭제해도 리밋은 해제되지 않습니다. 자동 orphan 정리(`cleanup.enabled`)는 orphan 디렉토리를 삭제할 뿐 리밋을 해제하지 않습니다.

| 남는 것 | 위치 |
|---|---|
| 쿼타 리밋, 계속 강제됨 (Btrfs: 서브볼륨의 qgroup에 있음) | 파일시스템 |
| XFS / ext4만: 디렉토리의 프로젝트 ID와 `/export/...` 같은 컨테이너 경로 항목 | 파일시스템, NFS 서버의 `/etc/projects`, `/etc/projid` |
| `nfs.io/*` 어노테이션 | PersistentVolume |
| 상태 디렉토리(`state.hostPath`), 감사 로그(`audit.hostPath`) | NFS 서버 |
| CRD와 `QuotaPolicy` 오브젝트 | 클러스터 |
| 네임스페이스와 노드 레이블 | 클러스터 |

다시 설치할 계획이면 모두 그대로 두십시오.

#### 빠른 시작 테스트 볼륨의 리밋 제거

XFS와 ext4: [빠른 시작](#2-쿼타-강제-확인)의 `kubectl delete` 후 NFS 서버에서 실행합니다. PV `quota-test`의 프로젝트 이름은 항상 `pv_quota_test`입니다. 아래 명령은 에이전트가 두 파일을 쓸 때 잡는 잠금을 사용하지 않으므로, 프로비저닝 중인 볼륨이 없을 때 실행하십시오.

```bash
id=$(awk -F: '$1=="pv_quota_test"{print $2}' /etc/projid); echo "id=$id"   # 숫자 id 하나만 출력되지 않으면 중단
case "$id" in ''|*[!0-9]*) echo 'unexpected id, stop' >&2; id= ;; esac
grep "^$id:" /etc/projects     # 이 한 줄만 나와야 함: $id:/export/quota-test

# XFS
sudo xfs_quota -x -c "limit -p bhard=0 $id" "$(findmnt -no TARGET -T /srv/nfs/k8s)"
# ext4
sudo setquota -P "$id" 0 0 0 0 "$(findmnt -no TARGET -T /srv/nfs/k8s)"

# cp로 제자리에 덮어씀: 실행 중인 에이전트가 바로 이 파일을 마운트하고 있으므로 파일을 교체(sed -i, mv)하지 말 것
tmp=$(mktemp)
grep -v "^$id:" /etc/projects > "$tmp"; sudo cp "$tmp" /etc/projects
grep -v '^pv_quota_test:' /etc/projid > "$tmp"; sudo cp "$tmp" /etc/projid
rm "$tmp"
```

Btrfs는 이 파일들에 항목이 없습니다. 리밋은 서브볼륨에 속하며, 빠른 시작의 `btrfs subvolume delete`가 테스트 볼륨을 제거합니다.

#### 에이전트의 모든 리밋 제거 (XFS와 ext4)

> **경고:** 이것은 별도의, 의도적인 작업입니다. **사용 중인 볼륨의 리밋이 제거되어** 해당 파드가 파일시스템 전체를 채울 수 있게 됩니다. 에이전트를 삭제했다는 이유만으로 실행하지 마십시오. 먼저 에이전트를 삭제하십시오. 그렇지 않으면 리밋이 다시 적용됩니다.

`/etc/projects`와 `/etc/projid`는 관리자와 함께 쓰는 파일이며, 관리자의 프로젝트도 같은 디렉토리 아래 경로를 가질 수 있습니다. 경로 접두사가 일치하는 줄 전체를 대상으로 작업하지 마십시오. 에이전트는 이름이 `pv_`로 시작하고, ID가 그 이름에서 유도되며(이름의 해시 또는 그 뒤 4095개 ID 중 하나), 해당 ID의 이름과 경로가 각각 하나뿐이고, 경로가 export 안에 있을 때만 자기 매핑으로 간주합니다. 다음 읽기 전용 스크립트가 이 검사를 적용합니다:

```bash
python3 -I - <<'EOF'
base = "/export/"   # config.nfsBasePath (--nfs-base-path) 뒤에 "/"
def rows(f):
    lines = (l.strip() for l in open(f))
    return [l.split(":", 1) for l in lines if l and not l.startswith("#") and ":" in l]
projects, projid = rows("/etc/projects"), rows("/etc/projid")   # id:path, name:id
for name, i in projid:
    h = 2166136261
    for c in name:
        h = ((h ^ ord(c)) * 16777619) & 0xFFFFFFFF
    h = h % 4294967293 + 1
    paths = [p for k, p in projects if k == i]
    names = [n for n, k in projid if k == i]
    if (name.startswith("pv_") and i.isdigit() and (int(i) - h) % 2**32 < 4096
            and len(names) == 1 and len(paths) == 1 and len(paths[0]) > len(base)
            and paths[0].startswith(base) and ".." not in paths[0].split("/")
            and sum(1 for n, _ in projid if n == name) == 1):
        print(i, name, paths[0])
EOF
```

출력을 `kubectl get pv`와 비교하십시오. 이름은 `pv_` 뒤에 PV 이름의 `-`를 `_`로 바꾸고 32자로 자른 값을 붙인 것입니다. `nfs.io/project-name`으로 이름을 지정한 프로젝트는 나오지 않으며, 에이전트도 이를 자기 것으로 간주하지 않습니다. 제거하기로 결정한 ID의 리밋만 해제합니다:

```bash
# XFS
sudo xfs_quota -x -c 'limit -p bhard=0 <id>' "$(findmnt -no TARGET -T /srv/nfs/k8s)"
# ext4
sudo setquota -P <id> 0 0 0 0 "$(findmnt -no TARGET -T /srv/nfs/k8s)"
```

그 다음 해당 ID의 줄을 `/etc/projects`에서 먼저, 대응하는 이름을 `/etc/projid`에서 나중에 지웁니다. 두 파일의 사본을 남기고 다른 줄은 모두 그대로 두십시오.

#### Btrfs의 리밋 제거

Btrfs는 `/etc/projects`나 `/etc/projid` 항목이 없습니다. 리밋은 각 볼륨 서브볼륨의 qgroup에 있습니다. 위의 경고가 똑같이 적용됩니다. `nfs.io/enforced-limit-bytes` 어노테이션이 있는 PV가 에이전트가 리밋을 설정한 PV입니다(어노테이션을 지우기 전에 목록을 확인하십시오):

```bash
# 에이전트가 리밋을 적용한 PV
kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.nfs\.io/enforced-limit-bytes}{"\n"}{end}'
# NFS 서버에서: 리밋을 확인한 뒤 볼륨 하나씩 제거
sudo btrfs qgroup show -re "$(findmnt -no TARGET -T /srv/nfs/k8s)"
sudo btrfs qgroup limit none /srv/nfs/k8s/<dir>
```

#### 어노테이션, 상태, CRD 제거

위의 리밋과는 독립적입니다:

```bash
# PV 어노테이션 (직접 지정한 nfs.io/project-name은 유지)
kubectl annotate pv <pv-name> nfs.io/quota-status- nfs.io/quota-status-reason- \
  nfs.io/enforced-limit-bytes- nfs.io/policy-decision-

# 상태, 로그, 모든 QuotaPolicy까지 지울 때만
sudo rm -rf /var/lib/nfs-quota-agent /var/log/nfs-quota-agent
kubectl delete crd quotapolicies.quota.nfs.io
```

### Helm Chart Values

| 키 | 기본값 | 설명 |
|----|--------|------|
| `image.repository` | `ghcr.io/dasomel/nfs-quota-agent` | 이미지 저장소 |
| `imagePullSecrets` | `[]` | 이미지 pull secret |
| `nameOverride` | `""` | 리소스 이름의 차트 이름 재정의 |
| `fullnameOverride` | `""` | 전체 리소스 이름 재정의 |
| `image.tag` | `""` (appVersion) | 이미지 태그 |
| `image.digest` | `""` | digest로 이미지를 고정(`sha256:<64 hex>`). 설정하면 `repository@digest`로 렌더링하고 `tag`는 무시. `hack/update-chart-digest.py`로 기록 가능 |
| `config.nfsBasePath` | `/export` | 컨테이너 내 마운트 경로 |
| `config.nfsServerPath` | `/data` | NFS 서버 export 경로 |
| `config.provisionerName` | `nfs.csi.k8s.io` | 필터링할 프로비저너 |
| `config.processAllNFS` | `false` | 모든 NFS PV 처리 여부 |
| `config.syncInterval` | `30s` | 동기화 주기 |
| `kubeAPI.qps` / `kubeAPI.burst` | unset | Kubernetes API 클라이언트 제한; 미설정 시 바이너리 기본값 (50/100) |
| `config.metricsAddr` | `:9090` | 메트릭 서버 주소. 비우면 엔드포인트 끔 |
| `webUI.enabled` | `false` | 웹 UI 대시보드 활성화 |
| `webUI.addr` | `:8080` | 웹 UI 리슨 주소 |
| `webUI.auth.existingSecret` | `""` | 대시보드 API 베어러 토큰을 담은 기존 Secret. 비어 있으면 API에 인증 없음 |
| `webUI.auth.secretKey` | `token` | 해당 Secret의 키 |
| `audit.enabled` | `false` | 감사 로깅 활성화 |
| `audit.logPath` | `/var/log/nfs-quota-agent/audit.log` | 감사 로그 파일 경로 |
| `audit.hostPath` | `/var/log/nfs-quota-agent` | 감사 로그 호스트 경로. 컨테이너의 `/var/log/nfs-quota-agent`에 마운트되므로 `audit.logPath`는 그 아래에 두십시오 |
| `cleanup.enabled` | `false` | 고아 디렉토리 자동 정리 활성화 |
| `cleanup.interval` | `1h` | 정리 실행 주기 |
| `cleanup.gracePeriod` | `24h` | 삭제 전 유예 기간 |
| `cleanup.dryRun` | `true` | 드라이런 모드 (실제 삭제 안함) |
| `state.hostPath` | `/var/lib/nfs-quota-agent` | 상태 볼륨의 호스트 경로 (항상 마운트) |
| `state.path` | `/var/lib/nfs-quota-agent` | 상태 볼륨의 마운트 경로. `--state-dir` 값 |
| `ha.activeFile` | `""` | HA 활성 표시 파일의 컨테이너 내부 경로(예: `state.path` 아래). 비어 있으면 HA 게이트 비활성화. [ha-dr](docs/ha-dr.md) 참고 |
| `history.enabled` | `false` | 사용량 히스토리 추적 활성화 |
| `history.path` | `/var/lib/nfs-quota-agent/history.json` | 히스토리 파일 경로 |
| `history.interval` | `5m` | 히스토리 스냅샷 주기 |
| `history.retention` | `720h` | 히스토리 보관 기간 (30일) |
| `policy.enabled` | `false` | 웹 UI의 자문(advisory)용 네임스페이스 쿼터 정책/위반 조회 활성화 (정보 제공용, 실제 쿼터 크기에는 영향 없음) |
| `quotaPolicy.enabled` | `false` | `QuotaPolicy` 커스텀 리소스 적용 |
| `quotaPolicy.singleWriter` | `false` | `QuotaPolicy` status 기록. `quotaPolicy.enabled`인 노드가 정확히 하나일 때만 |
| `events.enabled` | `false` | PV별 쿼터 처리 결과를 `events.k8s.io/v1` Kubernetes Event로 발행 ([ADR-0002](docs/adr/0002-kubernetes-events-and-retry-metrics.md) 참조); true일 때만 `events.k8s.io` create/patch ClusterRole 규칙도 함께 렌더링됨 — 권한 확장 변경이므로 멀티테넌트 클러스터에서는 활성화 전 리뷰 필요 |
| `nfsExport.hostPath` | `/data` | NFS export 호스트 경로 |
| `nodeSelector` | `nfs-server: "true"` | 노드 셀렉터. DaemonSet 파드는 일치하는 모든 노드에 배치되므로 비워 둘 수 없음(렌더링 시 거부) |
| `tolerations` | control-plane `NoSchedule` | 기본값: `node-role.kubernetes.io/control-plane` 허용 (`Exists`, `NoSchedule`) |
| `affinity` | `{}` | 파드 affinity |
| `serviceAccount.create` | `true` | ServiceAccount 생성 |
| `serviceAccount.annotations` | `{}` | ServiceAccount 어노테이션 |
| `serviceAccount.name` | `""` | ServiceAccount 이름 (비어 있으면 릴리스 전체 이름, 생성하지 않으면 `default`) |
| `securityContext.privileged` | `true` | 컨테이너 보안 컨텍스트. 쿼타 명령에 privileged 필요 |
| `podSecurityContext` | `{}` | 파드 보안 컨텍스트 |
| `podAnnotations` | `{}` | 파드 어노테이션 |
| `podLabels` | `{}` | 파드 라벨 |
| `hostPID` | `false` | 호스트 PID 네임스페이스 공유. 에이전트에는 필요 없음 |
| `probes.startup.enabled` | `true` | startup probe 활성화 (메트릭 포트의 `/health`) |
| `probes.startup.initialDelaySeconds` | `0` | startup probe `initialDelaySeconds` |
| `probes.startup.periodSeconds` | `10` | startup probe `periodSeconds` |
| `probes.startup.timeoutSeconds` | `5` | startup probe `timeoutSeconds` |
| `probes.startup.failureThreshold` | `30` | startup probe `failureThreshold` |
| `probes.liveness.enabled` | `true` | liveness probe 활성화 (메트릭 포트의 `/health`) |
| `probes.liveness.initialDelaySeconds` | `0` | liveness probe `initialDelaySeconds` |
| `probes.liveness.periodSeconds` | `20` | liveness probe `periodSeconds` |
| `probes.liveness.timeoutSeconds` | `5` | liveness probe `timeoutSeconds` |
| `probes.liveness.failureThreshold` | `3` | liveness probe `failureThreshold` |
| `probes.readiness.enabled` | `true` | readiness probe 활성화 (메트릭 포트의 `/ready`) |
| `probes.readiness.initialDelaySeconds` | `0` | readiness probe `initialDelaySeconds` |
| `probes.readiness.periodSeconds` | `10` | readiness probe `periodSeconds` |
| `probes.readiness.timeoutSeconds` | `5` | readiness probe `timeoutSeconds` |
| `probes.readiness.failureThreshold` | `3` | readiness probe `failureThreshold` |
| `updateStrategy.type` | `RollingUpdate` | DaemonSet 롤아웃 전략 |
| `updateStrategy.rollingUpdate.maxUnavailable` | `1` | 롤링 업데이트 중 동시에 갱신하는 최대 노드 수 |
| `service.enabled` | `true` | 메트릭 서비스 활성화 |
| `service.type` | `ClusterIP` | 서비스 타입 |
| `service.port` | `9090` | 서비스 포트 |
| `service.uiPort` | `8080` | 웹 UI의 서비스 포트 (`webUI.enabled`일 때만) |
| `service.annotations` | `{}` | Service 어노테이션 |
| `resources.limits.memory` | `128Mi` | 메모리 제한 |
| `resources.limits.cpu` | `100m` | CPU 제한 |
| `resources.requests.memory` | `64Mi` | 메모리 요청량 |
| `resources.requests.cpu` | `50m` | CPU 요청량 |
| `image.pullPolicy` | `IfNotPresent` | 이미지 풀 정책 |
| `metrics.serviceMonitor.enabled` | `false` | 프로메테우스 ServiceMonitor 활성화 |
| `metrics.serviceMonitor.interval` | `""` | 메트릭 수집 주기 |
| `metrics.serviceMonitor.scrapeTimeout` | `""` | 메트릭 수집 타임아웃 |
| `metrics.serviceMonitor.labels` | `{}` | ServiceMonitor 라벨 |
| `metrics.serviceMonitor.honorLabels` | `true` | 타깃 라벨보다 수집한 `namespace`(claim의 것)를 유지 |
| `metrics.prometheusRule.enabled` | `false` | 프로메테우스 경보 룰 활성화 |
| `metrics.prometheusRule.labels` | `{}` | PrometheusRule 라벨 |
| `metrics.prometheusRule.syncStaleSeconds` | 미설정 | `NFSQuotaSyncStale`이 발생하는 마지막 전체 동기화의 경과 시간(초)이며, `NFSQuotaUsageSampleStale`은 이 시간 동안 완료된 사용량 샘플이 없으면 발생합니다. 미설정이면 `config.syncInterval`의 10배이며, 주기를 정수 h/m/s로 쓰지 않았다면 필수 |
| `dashboard.enabled` | `false` | Grafana 대시보드 ConfigMap 배포 |
| `dashboard.labels` | `{}` | 대시보드 ConfigMap 추가 라벨 |
| `dashboard.annotations` | `{}` | 대시보드 ConfigMap 어노테이션 |
| `podDisruptionBudget.enabled` | `true` | PodDisruptionBudget 생성. `kubectl drain`은 막지 않으며, 에이전트 파드의 직접 eviction은 거부됨 |
| `podDisruptionBudget.maxUnavailable` | `1` | 최대 비가용 파드 수 |
| `podDisruptionBudget.minAvailable` | 미설정 | 최소 가용 파드 수. 템플릿은 0이 아닌 필드를 모두 렌더링하고 Kubernetes에서 두 필드는 상호 배타적이므로 `maxUnavailable=null`도 함께 설정하십시오 |
| `networkPolicy.enabled` | `false` | NetworkPolicy 활성화 |
| `networkPolicy.annotations` | `{}` | NetworkPolicy 어노테이션 |
| `networkPolicy.ingress.from` | `[]` | 선택적 인그레스 'from' 셀렉터 목록 (빈 목록 시 모든 소스 허용) |
| `networkPolicy.egress.enabled` | `false` | NetworkPolicy 이그레스 규칙 활성화 (DNS UDP/TCP 53 및 API 서버) |
| `networkPolicy.egress.apiServer` | `[]` | 허용할 API 서버 CIDR/포트 목록 (빈 목록 시 모든 목적지 허용) |

### 에어갭 설치

태그된 릴리스마다 `nfs-quota-agent-<version>-offline.tar.gz`를 배포합니다. **외부 네트워크 접속이 전혀 없는** 클러스터에 설치하기 위한 번들로, OCI 아카이브 형태의 멀티 아키텍처 에이전트 이미지, 패키징된 Helm 차트, `hack/verify-release.py`, `hack/compatibility-matrix.json`이 들어 있습니다. 전체 절차는 번들의 `BUNDLE-README.md`를 참고하십시오(`skopeo copy`로 사설 레지스트리에 이미지를 올리고, `hack/update-chart-digest.py` 또는 `--set image.digest=...`로 차트를 그 digest에 고정한 뒤 `helm install`).

사용하기 전에 내려받은 번들을 검증하십시오:

```bash
# 신뢰할 수 있는 별도 체크아웃을 사용하십시오. 검증 대상 번들에 들어 있는
# verifier나 trusted root는 쓰지 마십시오.
git clone --depth 1 --branch v<version> https://github.com/dasomel/nfs-quota-agent.git /tmp/nfs-quota-agent-verify

python3 /tmp/nfs-quota-agent-verify/hack/verify-release.py \
  --bundle nfs-quota-agent-<version>-offline.tar.gz \
  --manifest release-manifest.json \
  --trusted-root /tmp/nfs-quota-agent-verify/hack/sigstore-trusted-root.json \
  --require-signatures
```

번들 아카이브의 체크섬, OCI 아카이브의 이미지 digest와 릴리스 매니페스트의 일치, 번들 안 차트 `.tgz`와 매니페스트의 차트 체크섬 일치를 확인하며, 매니페스트와 번들 모두에 유효한 cosign 서명을 요구합니다. 번들을 로컬에서 만들려면 `make help`의 `release-bundle` 타깃을 참고하십시오(이미 빌드된 이미지 참조와 패키징된 차트가 필요: `IMAGE_REF=... CHART_TGZ=...`).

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
| `--state-dir` | `/var/lib/nfs-quota-agent` | `/etc/projects`와 `/etc/projid`의 잠금 파일과 크래시 복구용 백업([마지막으로 다시 쓰기 전의 사본](#매핑-파일-다시-쓰기-되돌리기) 포함)과 [`cleanup`](#cleanup-명령어)이 읽는 설정을 두는 호스트 디렉토리 (비어 있으면 모두 비활성화) |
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

`--enable-policy`(`policy.enabled`)를 켜면 웹 UI가 네임스페이스별 스토리지 정책과 이를 위반한 클레임을 보여줍니다. LimitRange, ResourceQuota, 네임스페이스 어노테이션을 읽습니다. 이 화면은 정보 제공용이며, 에이전트는 이 값으로 쿼타 크기를 정하지 않습니다. 쿼타는 PV 용량 또는 [`QuotaPolicy`](#quotapolicy-선언적-filesystem-quota-policy)를 따릅니다.

**표시되는 최소/기본/최대값의 우선순위: LimitRange > Namespace Annotation.** 전역 기본값은 없습니다.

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

PVC용 LimitRange가 없으면 이 화면은 네임스페이스 어노테이션을 사용합니다:

| 어노테이션 | 설명 |
|------------|------|
| `nfs.io/default-quota` | 네임스페이스에 표시되는 기본 크기 (예: `10Gi`). 어떤 볼륨에도 적용되지 않음 |
| `nfs.io/max-quota` | 표시되는 최대값. 더 큰 클레임은 위반으로 표시되며 제한되지는 않음 (예: `100Gi`) |

## 동작 원리

1. **파일시스템 감지**: 시작 시 파일시스템 타입(XFS, ext4 또는 Btrfs) 자동 감지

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
   - **Btrfs**: 서브볼륨에 `btrfs qgroup limit` 설정
   - XFS와 ext4는 `projects`와 `projid` 파일에 프로젝트 항목 생성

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
│  │   xfs_quota / setquota / btrfs 명령어                  │ │
│  │              ↓                                         │ │
│  │   hostPath: /data  →  container: /export               │ │
│  └────────────────────────────────────────────────────────┘ │
│                          ↓                                  │
│  ┌────────────────────────────────────────────────────────┐ │
│  │          XFS/ext4/Btrfs 파일시스템 (/data)              │ │
│  │   프로젝트 쿼타는 로컬 파일시스템에서만 설정 가능          │ │
│  └────────────────────────────────────────────────────────┘ │
└─────────────────────────────────────────────────────────────┘
```

| 제약 사항 | 설명 |
|-----------|------|
| **쿼타 명령은 로컬 전용** | `xfs_quota`, `setquota`, `btrfs`는 로컬 파일시스템에서만 동작 |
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
| `state` | `/var/lib/nfs-quota-agent` | DirectoryOrCreate | 위 두 파일의 잠금과 [백업](#매핑-파일-다시-쓰기-되돌리기), 사용량 히스토리 |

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
        - name: state
          mountPath: /var/lib/nfs-quota-agent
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
    - name: state
      hostPath:
        path: /var/lib/nfs-quota-agent
        type: DirectoryOrCreate
```

**참고:** `/etc/projects`와 `/etc/projid` 파일은 XFS 및 ext4 프로젝트 쿼타 시스템에서 프로젝트 ID와 관련 경로를 추적하는 데 사용됩니다.

### 외부 NFS 서버 (클러스터 외부)

NFS 서버가 Kubernetes 클러스터의 일부가 **아닌** 경우 (예: NAS 어플라이언스, 외부 VM):

바이너리의 `--provisioner-name` 기본값은 레거시 `cluster.local/nfs-subdir-external-provisioner`입니다(차트는 `nfs.csi.k8s.io`를 전달). 따라서 아래 플래그가 없으면 csi-driver-nfs 볼륨은 건너뜁니다. PV가 nfs-subdir-external-provisioner에서 만들어진다면 레거시 값을 사용하십시오.

#### 옵션 1: NFS 서버에서 직접 에이전트 실행 (권장)

```bash
# NFS 서버에서 (Kubernetes 외부)

# 바이너리 다운로드 및 실행
./nfs-quota-agent \
  --kubeconfig=/path/to/kubeconfig \
  --nfs-base-path=/data \
  --nfs-server-path=/data \
  --provisioner-name=nfs.csi.k8s.io \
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
  --nfs-server-path=/data \
  --provisioner-name=nfs.csi.k8s.io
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
sudo touch /etc/projects /etc/projid   # 파일이 없으면 Docker가 디렉토리를 만듭니다
docker run -d \
  --name nfs-quota-agent \
  --privileged \
  -v /data:/export \
  -v /dev:/dev \
  -v /etc/projects:/etc/projects \
  -v /etc/projid:/etc/projid \
  -v /var/lib/nfs-quota-agent:/var/lib/nfs-quota-agent \
  -v /path/to/kubeconfig:/kubeconfig:ro \
  ghcr.io/dasomel/nfs-quota-agent:0.7.2 \
  --kubeconfig=/kubeconfig \
  --nfs-base-path=/export \
  --nfs-server-path=/data \
  --provisioner-name=nfs.csi.k8s.io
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

# 웹 UI 대시보드 실행
nfs-quota-agent ui --path=/data --addr=:8080
```

### 스크립트 사용: JSON 출력과 종료 코드

`status`, `top`, `audit`는 `--format=json`을 지원합니다(기본값 `table`). 이때 stdout에는 JSON만 출력되고 경고와 오류는 stderr로 나갑니다. 크기는 정수 바이트, 시각은 RFC 3339입니다. `status`와 `top` 문서의 필드 이름은 lowerCamelCase이며 모든 필드가 항상 존재하고, 값이 없으면 `null`입니다. `audit`는 감사 로그의 항목을 그대로 출력하므로 로그의 `snake_case` 이름을 쓰며, 항목에 기록되지 않은 필드는 생략합니다. UTF-8이 아닌 파일 이름은 잘못된 바이트가 U+FFFD로 바뀝니다.

| 명령 | 문서 |
|---|---|
| `status` | `timestamp`, `path`, `filesystem`, `disk{total,used,available,usedPct}`, `pvStatusAvailable`, `summary{totalDirectories,totalUsed,totalQuota,warningCount,exceededCount,failedCount}`, `quotas[]`, `warnings[]`. 행 필드는 `directory`, `path`, `used`, `quota`, `usedPct`(쿼터 대비 비율), `status`(`ok`, `warning`, `exceeded`, `no_quota`, `unknown`), `pvName`, `quotaStatus`(`failed` 또는 `null`), `quotaStatusReason`, `enforcedLimitBytes`. 모든 행을 출력하며 `--all`은 표에만 적용됩니다 |
| `top` | 스냅샷마다 한 줄(JSON Lines): `timestamp`, `path`, `filesystem`, `disk`, `quotas[]`(앞의 행 필드 6개, `-n`개까지), `warnings[]`. `--watch`면 5초마다 한 줄 |
| `audit` | 항목마다 한 줄(JSON Lines), 오래된 것부터, 로그 파일에 저장된 그대로: `timestamp`, `action`, `path`, `success`, 그리고 기록된 경우 `correlation_id`, `pv_name`, `namespace`, `pvc_name`, `reason`, `replaced_by_pv`, `project_id`, `project_name`, `old_quota_bytes`, `new_quota_bytes`, `enforced_quota_bytes`, `fs_type`, `error`, `node_name`, `agent_id`, `policy{name,uid,generation,outcome,decision_id}`. 일치하는 항목이 없으면 아무것도 출력하지 않습니다. 항목이 아닌 로그 줄은 건너뛰고 그 수를 stderr에 알립니다(`/api/audit`에서는 `skipped`) |

**한도를 읽지 못하면**(보고 명령 실패 또는 도구의 오류 보고, projects 또는 projid 파일을 읽을 수 없음, 파일 시스템 미확인, 프로젝트 쿼터가 강제되지 않아 보고가 비어 있음, 한도가 다른 경로로 기록됨) `status`와 `top` 문서에 `"quotaReportAvailable": false`가 붙고, 각 행은 `"status": "unknown"`, `"limitKnown": false`, `quota`와 `usedPct`는 `null`입니다. 이때 `used`는 파일 크기 합계입니다. `summary.totalQuota`, `warningCount`, `exceededCount`는 `0`이 아니라 `null`이며 이유는 `warnings[]`에 있습니다. 이 두 필드는 "항상 존재"의 예외로, `false`일 때만 출력됩니다. `report`도 `quota_report_available`, `limit_known`, `quota_bytes`, `used_pct`, `total_quota_bytes`, `warning_count`, `exceeded_count`로 같게 표시하고(CSV에서는 빈 칸) `warnings[]`를 더합니다. 종료 코드는 `0`입니다.

**PV 목록을 읽지 못하면**(클러스터는 있으나 목록 조회가 실패하거나 시간 초과) `status` 문서에 `"pvStatusAvailable": false`가 붙고, 각 행은 `"pvKnown": false`이며 PV 필드는 `null`, `summary.failedCount`는 `0`이 아니라 `null`이고 이유는 `warnings[]`에 있습니다. `pvKnown`은 `false`일 때만 출력됩니다. 클러스터가 없을 때는 달라지지 않습니다. 종료 코드는 `0`입니다.

```bash
# 쿼터의 90% 이상을 쓴 디렉토리
nfs-quota-agent status --path=/data --format=json | jq -r '.quotas[] | select(.status == "warning" or .status == "exceeded") | .path'

# 누락된 정보가 있으면 실패 처리
nfs-quota-agent status --path=/data --format=json | jq -e '.warnings == []' >/dev/null

# 가장 큰 디렉토리를 5초마다 출력
nfs-quota-agent top --path=/data --watch --format=json | jq --unbuffered -r '.quotas[0].path'

# 실패한 작업
nfs-quota-agent audit --format=json --fails-only | jq -r '[.timestamp, .pv_name, .error] | @tsv'
```

| 종료 코드 | 의미 |
|---|---|
| `0` | 완료. 필터에 해당하는 항목이 없어도 0입니다. `status`와 `top`은 PV 목록을 읽지 못하거나 쿼터 리포트가 실패해도 0이며 `warnings`에 표시됩니다(`top` 표, 그리고 리포트 실패 시 `status` 표에는 아무 표시가 없습니다) |
| `1` | 명령 실패(파일시스템 감지 실패, audit 로그 읽기 실패, 잘못된 `--start`, `--end`, 주기 값, 알 수 없는 명령). JSON 문서는 출력되지 않습니다 |
| `2` | 알 수 없는 플래그이거나 허용되지 않는 값. 메시지에 플래그와 허용 값이 표시됩니다. 예상하지 않은 인자가 있는 경우도 2입니다(`completion`의 셸 이름과 `help`의 명령 이름만 인자를 받습니다). 아무 작업도 하지 않습니다. `version`과 `help`, 그리고 셸 이름 뒤의 `completion`은 알 수 없는 플래그를 무시하고 0으로 종료합니다 |

**스크립트 업그레이드.** v0.7.1부터는 이전에 종료 코드 0이었거나 조용히 다른 값으로 처리되던 입력을 거부합니다. 알 수 없는 `audit --action`(`create`처럼 대소문자가 틀린 경우 포함)은 빈 결과였고, 알 수 없는 `audit --format`은 `text` 형식, 알 수 없는 `report --format`은 표, 음수 `top -n`은 빈 표를 출력했습니다. 플래그가 아닌 인자는 그 뒤의 모든 플래그와 함께 무시되었지만(`cleanup --dry-run false --force`는 dry run으로 실행) 이제는 거부합니다. 불리언 플래그는 `--process-all-nfs=true`, `--dry-run=false`처럼 `--flag=true` / `--flag=false`로 씁니다. `--process-all-nfs true`로 쓰면 그 값과 뒤의 모든 플래그가 조용히 버려졌습니다. 음수 `audit --limit`, 그리고 0 이하의 `--sync-interval`(해당 기능을 켠 경우의 `--cleanup-interval` / `--history-interval`)로 실행한 `run`은 비정상 종료했으며, 이제는 시작 시 메시지를 출력하고 멈춥니다. `audit --format=json`은 더 이상 항목 앞의 `Found N audit entries:` 줄이나, 항목이 없을 때의 `No audit entries found matching the filter.`를 출력하지 않습니다. 항목 줄은 그대로입니다.

셸 자동완성(`nfs-quota-agent completion bash|zsh|fish`)은 바이너리가 받는 플래그에서 생성됩니다. 업그레이드 후 설치한 스크립트를 다시 생성하십시오.

### `cleanup` 명령어

`cleanup`은 어떤 PV도 디렉토리를 쓰지 않는 프로젝트의 리밋을 해제하고(PV를 삭제해도 리밋은 남습니다) `/etc/projects`, `/etc/projid`의 해당 줄을 지웁니다. 디렉토리는 삭제하지 않습니다. XFS와 ext4 전용이며, Btrfs에서는 지원하지 않는다고 알리고 아무것도 하지 않습니다.

`--dry-run=false`를 주지 않으면 드라이런이고, 주면 삭제 전에 확인을 묻습니다(`--force`는 확인 생략). 드라이런은 삭제 대상의 ID, 이름, 현재 리밋, 경로와, 그 밖의 미사용 매핑을 건너뛰는 이유와 함께 보여 줍니다.

차트로 설치했다면 NFS 서버 노드의 에이전트 파드 안에서 실행하십시오(권장). 거기서는 에이전트의 설정을 그대로 쓸 수 있습니다. 에이전트는 시작할 때마다 `--nfs-base-path`, `--nfs-server-path`, `--provisioner-name`을 상태 디렉토리의 `agent-settings.json`에 기록하며, `cleanup`은 `--path`, `--nfs-server-path`, `--provisioner-name` 중 생략한 것을 여기서 가져오고 헤더에 그렇게 표시합니다.

```bash
# 드라이런
kubectl exec -n nfs-quota-agent ds/nfs-quota-agent -- /nfs-quota-agent cleanup

# 확인 후 삭제
kubectl exec -it -n nfs-quota-agent ds/nfs-quota-agent -- /nfs-quota-agent cleanup --dry-run=false
```

직접 준 플래그가 기록된 값과 다르면 실행을 거부하며(드라이런은 목록을 보여 주고 거부될 것임을 알립니다), `--allow-empty-pv-list`로도 무시할 수 없습니다. 메시지에는 플래그, 두 값, 파일 경로가 나옵니다. 이전 에이전트로 롤백한 경우처럼 파일이 오래된 것이면 삭제하십시오. 기록을 읽을 수 없거나 형식이 깨졌거나 알 수 없는 형식 버전이어도 실제 삭제 실행을 거부합니다.

기록이 없으면(이전 에이전트, 비어 있거나 에이전트의 것이 아닌 `--state-dir`) 실제 삭제 실행에는 `--path`가 필요합니다. 드라이런은 기본값 `/data`로 계속하고 그렇게 알립니다. 파일에는 에이전트가 보는 경로(`/export/...`)가 기록되므로 `--path`는 에이전트의 `--nfs-base-path`와 정확히 같아야 합니다. 상위 디렉토리를 주면 PV 경로가 해당 디렉토리를 보호하지 못하고, 프로젝트 이름 검사와 아래의 경로 끝 검사만 남습니다. `--nfs-server-path`도 에이전트와 같아야 하며, `--provisioner-name`은 에이전트의 값과 같아야 합니다(차트 기본값은 `nfs.csi.k8s.io`, 바이너리 기본값은 레거시 `cluster.local/nfs-subdir-external-provisioner`).

```bash
kubectl exec -n nfs-quota-agent ds/nfs-quota-agent -- /nfs-quota-agent cleanup \
  --path=/export --nfs-server-path=/data --provisioner-name=nfs.csi.k8s.io
```

기록은 에이전트 자신의 플래그가 맞는 만큼만 맞습니다.

| 플래그 | 기본값 | |
|---|---|---|
| `--path` | 기록된 값, 없으면 `/data` | 에이전트의 `--nfs-base-path`. 실제 삭제 실행에는 직접 주거나 기록되어 있어야 합니다 |
| `--nfs-server-path` | 기록된 값, 없으면 `/data` | 에이전트의 `--nfs-server-path` |
| `--provisioner-name` | 기록된 값, 없으면 `cluster.local/nfs-subdir-external-provisioner` | 에이전트의 `--provisioner-name` |
| `--projects-file`, `--projid-file` | `/etc/projects`, `/etc/projid` | 에이전트가 쓰는 파일. 이전 릴리스가 읽던 `<path>/projects`, `<path>/projid`는 더 이상 읽지 않으며, 존재하고 내용이 다르면 경고합니다. 두 파일은 반드시 있어야 하며, 없으면 드라이런도 오류로 중단합니다 |
| `--audit-log` | 비어 있음(기록 안 함) | 삭제와 실패를 reason `cleanup_command`인 `DELETE` 항목으로 기록합니다. 남은 이름 줄은 reason `cleanup_leftover`입니다(리밋을 해제하지 않았습니다). `audit.enabled`라면 `/var/log/nfs-quota-agent/audit.log` |
| `--state-dir` | `/var/lib/nfs-quota-agent` | 매핑 파일의 잠금과 다시 쓰기 전 [백업](#매핑-파일-다시-쓰기-되돌리기), 에이전트가 기록한 설정. 에이전트와 같은 디렉토리여야 함(호스트에서는 chart의 `state.hostPath`). 비어 있으면 모두 비활성화 |
| `--allow-empty-pv-list` | 꺼짐 | 클러스터에 이 export의 PV가 정말 없을 때: PV 목록이 비었거나 이 export의 것이 없어도 삭제합니다(아래 참고) |

다음을 모두 만족하는 프로젝트만 삭제하고, 아니면 건너뜁니다.

- 이름이 `pv_`로 시작하고 ID가 에이전트가 그 이름에서 만드는 값이어야 합니다. 커스텀 `nfs.io/project-name`은 삭제하지 않습니다
- 이름과 경로가 정확히 하나씩이고 경로가 `--path` 안에 있어야 합니다
- 어떤 PV의 데이터도 그 경로나 그 하위·상위에 있을 수 없고, 그 이름을 쓰는 PV가 없어야 합니다(각 삭제 직전에 다시 확인)
- 경로의 끝이 어떤 PV의 export 하위 경로와 디렉토리 이름 단위로 일치하지 않아야 합니다(`pvc-a`에 있는 PV라면 `<아무 경로>/pvc-a`. `--nfs-server-path` 밖의 PV 경로는 마지막 디렉토리 이름). 그런 경로는 다른 base 아래의 PV 데이터로 보이므로 `--path`를 확인하십시오. 끝이 우연히 같은 실제 고아도 남으며, 직접 삭제해야 합니다
- `--provisioner-name` 드라이버나 `nfs.csi.k8s.io`의 CSI PV 중 `share`가 없는 것이 없어야 합니다. 데이터 위치를 알 수 없으므로 아무것도 삭제하지 않습니다. 다른 드라이버(블록 스토리지)의 그런 PV는 막지 않습니다

`/etc/projects` 줄이 이미 없는 프로젝트(이전에 `/etc/projid` 줄 삭제가 실패한 경우)는, 그 이름을 만드는 PV가 없고 ID에 다른 이름이 없으면 남은 이름 줄로 나열합니다. 남은 줄에는 리밋을 설정하지 않습니다. 해당 ID의 리밋이 없다고 다시 읽힐 때만 줄을 지웁니다(ext4는 `repquota -P -n -v`에서 ID로만 읽습니다. `repquota -P`는 리밋이 설정되어 있어도 사용량이 없는 프로젝트를 생략하기 때문입니다. 보고서에 행이 없으면 project quota가 enforce 상태일 때만. 도구가 출력에 오류를 적었거나, ext4 보고서가 끝까지 출력되지 않았거나, ext4 행의 hard 리밋을 읽을 수 없으면 다시 읽은 것으로 보지 않습니다). 그렇지 않으면 줄을 남기고 건너뛴 항목으로 나열합니다. 위의 차단 조건은 남은 줄에도 똑같이 적용됩니다.

줄은 에이전트가 쓰는 형태일 때만 인정합니다. 앞에 공백이 없고 ID는 순수 10진수(부호, 앞자리 0, 앞뒤 공백 없음)여야 합니다. 해당 ID에 다른 형태의 줄이 있는 프로젝트는 건드리지 않습니다.

PV 목록이 이 export의 클러스터로 보이지 않으면 실행 전체를 거부하고 0이 아닌 코드로 종료합니다. 목록이 비어 있거나, 어느 PV도 `/etc/projid`에 있는 프로젝트 이름을 갖지 않고, `--nfs-server-path` 아래 경로가 `--path` 하위의 존재하는 디렉토리나 `/etc/projects` 줄에 대응하지도 않는 경우입니다. 드라이런은 삭제 대상을 그대로 나열하고 거부될 것임을 알립니다. `--kubeconfig`, `--path`, `--nfs-server-path`를 확인한 뒤에만 `--allow-empty-pv-list`를 주십시오(예: 이 export의 마지막 PV를 삭제한 경우). 우연히 디렉토리나 볼륨 이름이 겹치는 다른 클러스터는 이 검사를 통과합니다.

`nfs.io/quota-status: applied` 어노테이션이 있는 PV의 프로젝트가 `/etc/projects`에 `--path`와 `--nfs-server-path`로 계산한 경로와 다른 경로로 기록되어 있어도 실행을 거부합니다. 플래그 중 하나가 틀린 것이며, 메시지에 두 경로가 모두 나옵니다. `--allow-empty-pv-list`로도 무시할 수 없습니다. 적용되고 매핑된 볼륨이 하나도 없으면 틀린 플래그를 이 방법으로 찾지 못합니다. 기록이 있어도 이 검사는 같습니다. 에이전트는 `Bound` PV에만 쿼터를 적용하므로, 이 어노테이션을 가진 채 새 경로로 복원되어 `Released`나 `Available`로 남은 볼륨은 명령을 계속 거부시킵니다. 그 PV가 복원본이거나 오래된 사본임을 알고 있다면, 먼저 `--kubeconfig`가 이 export의 클러스터인지 확인한 뒤 어노테이션을 제거하십시오: `kubectl annotate pv <name> nfs.io/quota-status-`.

리밋을 먼저 해제한 뒤 다시 읽어 확인합니다. 해제가 실패하거나, 다시 읽기가 실패하거나(`repquota`나 `xfs_quota`가 0으로 종료하면서 출력에 오류를 적은 경우 포함) 리밋이 여전히 보이면(XFS에서는 project quota가 enforce 상태가 아닐 때도) 줄을 남기고 실패를 보고하며 종료 코드가 0이 아닙니다. 남겨진 디렉토리는 이후 무제한입니다.

명령어와 에이전트는 상태 디렉토리의 `mapping-files.lock`에 거는 advisory `flock`으로 두 파일을 번갈아 쓰므로 서로의 줄을 잃지 않습니다(둘 다 같은 `--state-dir`를 쓰고 이 잠금이 있는 릴리스여야 하며, 잠금을 사용하지 않는 편집기나 스크립트는 막지 못합니다). 10초를 기다린 쪽은 포기하고 아무것도 쓰지 않습니다. 명령어는 줄을 남기고 0이 아닌 코드로 종료합니다. 에이전트의 쿼타 적용은 다음 sync에서 다시 시도합니다. 고아 디렉토리 삭제 중 시간이 초과되면 디렉토리는 삭제되고, 줄은 takeover나 `cleanup` 전까지 남습니다. 시작 시 두 파일의 크래시 복구를 확인하다가 초과되면 에이전트가 종료되고 다시 시작됩니다. `--state-dir`가 비어 있거나, 상태 디렉토리를 만들 수 없거나 디렉토리가 아니거나, 그 안의 잠금 파일을 열거나 만들 수 없거나(예: 읽기 전용 파일시스템), 파일시스템이 잠금을 지원하지 않으면 경고 후 잠금 없이 씁니다. 존재하지만 검색(search) 권한이 없는 상태 디렉토리나, 상위 디렉토리를 검색할 수 없는 경우는 다릅니다. `.pending`이 있을 수 있으므로 아무것도 쓰지 않으며 에이전트는 시작하지 않습니다. 프로젝트가 미사용이라는 명령어의 판단과 리밋 해제는 잠금이 보호하지 않으므로, 여전히 PV가 생성·변경·삭제되지 않을 때 실행하고 HA standby에서는 실행하지 마십시오.

드라이런 예:

```
NFS Quota Cleanup
=================

Path: /export (from the agent's settings)
NFS server path: /data (from the agent's settings)
Provisioner name: nfs.csi.k8s.io (from the agent's settings)
Mode: DRY-RUN (no changes)

Mapping files: /etc/projects, /etc/projid
Found 2 confidently active NFS PersistentVolume path(s), 0 ambiguous

Skipped 1 project(s) instead of guessing:

  [SKIP] 7 (webroot) /export/webroot — project name "webroot" was not derived by the agent (no "pv_" prefix)

Found 1 orphaned quotas:

PROJECT_ID   PROJECT_NAME                        LIMIT        PATH
------------------------------------------------------------------------------------------
<id>         pv_deleted_app_data                 10.0 GiB     /export/deleted-app-data  [dir exists (2.5 GiB)]

Dry-run mode: No changes made.
Run with --dry-run=false to remove orphaned quotas. Directories are not deleted.
```

#### 매핑 파일 다시 쓰기 되돌리기

`/etc/projects`나 `/etc/projid`에서 줄을 지우기 전에 파일을 상태 디렉토리에 `projects.pending` 또는 `projid.pending`으로 저장하고, 다시 쓴 내용이 디스크에 기록되면 `projects.prev` 또는 `projid.prev`로 이름을 바꿉니다. 따라서 `.pending`이 있다는 것은 다시 쓰기가 끝나지 않았다는 뜻이며, 다음 쓰기나 시작 때 파일 내용이 어떻든 `.pending`에서 복구합니다. `cleanup`은 쓰기 직전에만 복구하므로, 손상된 파일에 대한 드라이런은 사용 중인 프로젝트를 목록에 올릴 수 있습니다. 복구가 성공하고 `.pending`이 없어질 때까지는 아무것도 더 쓰지 않으며, 복구가 실패하면 에이전트는 시작하지 않습니다. 삭제된 매핑 파일은 다시 만들지 않습니다. `.prev`는 자동으로 복구하지 않습니다. 디스크가 가득 차면 백업이나 복구에 쓸 공간을 만들기 위해 `.prev`를 지웁니다. 그래도 백업할 공간이 없으면 삭제를 거부합니다. 줄은 지워지지 않고 에러에 상태 디렉토리가 표시되며, `.prev`는 이미 지워진 상태입니다. 해당 디렉토리의 공간을 확보하십시오. 줄은 `cleanup`처럼 이후에 다시 삭제할 때까지 남습니다.

대가도 있습니다. 이름을 바꾸기 직전에 크래시가 나면 지운 줄이 되살아나며, 다시 고아로 나타납니다. 줄을 추가하기 전에도 상태 디렉토리를 동기화하므로, 동기화하기 전에 강제 종료된 프로세스가 이름을 바꾼 `.pending`이 되살아나 그 줄을 지우지 않습니다. 이름을 바꾼 뒤 상태 디렉토리 동기화에 실패하면 경고만 남기는데, 이때 전원이 끊기면 `.pending`이 되살아날 수 있고 이를 복구하면 그 뒤에 추가된 줄도 사라집니다. 디렉토리 fsync를 지원하지 않는 파일시스템에서도 같은 일이 생길 수 있고, 다시 쓰는 도중 전원이 끊기면 `.pending`까지 사라져 백업 없이 잘린 파일만 남을 수도 있습니다. 이 경우 한 번 경고하며 쓰기나 시작을 막지 않습니다. `.pending`이 있는 동안 직접 편집한 내용은 복구할 때 덮어써집니다. 이전 릴리스는 `.pending`을 읽지 않으므로, 다시 쓰기가 실패했거나 중단된 뒤 롤백하려면 먼저 이 릴리스를 한 번 더 시작하거나 파일을 직접 복사하십시오.

`.bak`은 이전 릴리스가 남긴 파일이며 에이전트가 시작할 때만 처리합니다. 옆의 파일이 비어 있거나 형식이 깨져 있으면 한 번 복구되며, 이때 그 `.bak`이 만들어진 뒤 추가된 줄은 사라집니다. 옆의 파일이 정상이면 `.prev`가 됩니다. 더 최신인 `.pending`이 함께 있으면 복구하지 않고 경고를 남긴 뒤 `projects.bak.old` 또는 `projid.bak.old`로, 이미 있으면 `.bak.old.1`부터 `.bak.old.99` 중 처음 비어 있는 이름으로 바꿉니다. 이 파일들은 자동으로 읽거나 덮어쓰지 않으므로 확인한 뒤 삭제하십시오(모든 이름이 사용 중이면 `.bak`을 그대로 둡니다). 백업 없이 형식이 깨진 파일은 그대로 두고 시작할 때 에러 로그를 남깁니다. 중간에 끊긴 줄이 있으면 그 줄을 직접 지우기 전까지(파일을 제자리에서 편집) 해당 프로젝트의 쿼타를 적용할 수 없습니다.

마지막 다시 쓰기를 직접 되돌리려면, 에이전트와 `cleanup`이 쓰지 않는 동안 NFS 서버에서 두 파일을 비교한 뒤 제자리에 덮어씁니다(`cp /var/lib/nfs-quota-agent/projects.prev /etc/projects`. 파일이 파드에 bind mount되어 있으므로 `mv`는 쓰지 마십시오). 되돌아오는 것은 매핑 줄뿐이며 쿼타 한도나 디렉토리는 복구되지 않습니다. 그 다시 쓰기 이후에 추가된 줄은 `.prev`에 없으므로 다시 넣어야 합니다. 줄을 지울 때마다 `.prev`를 덮어쓰므로 각 파일의 마지막 다시 쓰기만 되돌릴 수 있습니다.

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
nfs_quota_used_bytes{directory="prod-data-xyz789",pv="pvc-0b6f2c1e",pvc="data",namespace="prod"} 10523566080
nfs_quota_limit_bytes{directory="prod-data-xyz789",pv="pvc-0b6f2c1e",pvc="data",namespace="prod"} 10737418240
nfs_quota_used_percent{directory="prod-data-xyz789",pv="pvc-0b6f2c1e",pvc="data",namespace="prod"} 98.01

# 요약 메트릭
nfs_quota_directories_total 45
nfs_quota_warning_count 3
nfs_quota_exceeded_count 1
# 0: 한도를 읽지 못함. 이때 warning, exceeded 개수가 없고 읽지 못한 볼륨은 limit, percent도
# 없어 사용량 알림이 해제됨: docs/troubleshooting_ko.md 참고
nfs_quota_report_available 1

# 위 사용량 값의 수집 시각
nfs_quota_usage_sample_timestamp_seconds 1798128010

# 쿼타 적용 및 동기화 상태
nfs_quota_agent_pv_status{status="applied",reason=""} 44
nfs_quota_agent_pv_status{status="failed",reason="UnsafePath"} 1
nfs_quota_agent_limits_enforcement_checked 1
nfs_quota_agent_limits_enforced 1
nfs_quota_agent_last_full_sync_timestamp_seconds 1798128000
```

디스크, 디렉토리별, 요약 값은 scrape가 읽지 않습니다. 백그라운드 sampler가
수집하고 scrape는 마지막 샘플을 출력만 합니다. 수집은 시작할 때, 이후 동기화
주기(`config.syncInterval` / `--sync-interval`)마다 시작되며, 이전 수집이 아직
진행 중이면 시작하지 않습니다. 값은 `nfs_quota_usage_sample_timestamp_seconds`,
즉 그 샘플의 수집이 시작된 시각 기준입니다(첫 샘플 전에는 0이며 사용량 시계열이
없음). 수집이 주기보다 짧으면 값은 최대 주기 1회와 수집 1회만큼 오래된 것이고,
그렇지 않으면 수집이 느린 만큼 오래됩니다. 느린 수집도 그대로 반영하며, 주기
5회보다 오래 걸렸으면 `WARN` 로그를 최대 1시간에 한 번 남깁니다. 멈춘 쿼터
리포트나 디렉토리 walk는 취소할 수 없어 에이전트 재시작 전까지 샘플링이 중단되며
`NFSQuotaUsageSampleStale`이 알립니다. 수집 중 panic은 로그에 남기고(같은 panic이
반복되면 최대 1시간에 한 번, 생략한 횟수를 함께 기록) 실패한 수집으로 처리하며 이전
샘플을 유지합니다. HA standby도 active 노드처럼 사용량을 수집해
노출합니다.

디렉토리별 시계열 3개는 볼륨과 테넌트를 알려 줍니다. `pv`는 디렉토리가 속한
PV이고, `pvc`와 `namespace`는 그 PV의 claim입니다. 에이전트가 리밋을 걸 PV만
셉니다. 즉 관리 대상(`provisionerName` / `processAllNFS`)이고 경로가 거부되지 않은
PV입니다(StorageClass를 선택하는 `QuotaPolicy`가 거부할 Released PV의 basename
매핑도 제외). Bound PV가 가장 우선하므로 다시 쓰는 디렉토리에는 새 claim의 이름이
붙고, 그다음이 Released, 그다음이 나머지 phase입니다. Released PV는 관리 여부와
무관하게 어떤 Bound PV가 그 디렉토리를 쓰기 전까지 이름을 유지합니다. 같은 순위
안에서는 직접 매핑이 basename 매핑보다 우선하고 그다음 PV 이름순이며, 모두 Bound이거나
모두 Bound가 아닌 basename 매핑만 둘 이상이면 어느 PV도 지정하지 않습니다. 값이 없으면 `pv`와 `pvc`는 빈 값이고 `namespace`는
노출하지 않습니다.

쿼터 적용과 마찬가지로 PV가 가리키는 NFS 서버는 비교하지 않습니다. NFS 서버가 둘
이상이면, 이 에이전트가 관리하는 다른 서버의 PV가 같은 export 경로를 쓰거나
basename이 로컬 디렉토리에 매핑될 때 로컬 PV와 구분하지 못합니다. export 경로를
서로 다르게 하고 `config.nfsServerPath`를 설정하거나, `processAllNFS`를 끄고
서버별 provisioner 이름을 다르게 하십시오.

이름은 마지막으로 성공한 전체 동기화가 조회한 PV에서 가져옵니다. PV나 claim을 새로 만들거나 바꾸거나 삭제하면 다음
동기화 뒤에야 반영되고, 동기화가 계속 실패하면(예: PV를 조회하지 못함) 이전 이름이
시간 제한 없이 남습니다.
`nfs_quota_agent_last_full_sync_timestamp_seconds`(`NFSQuotaSyncStale` 알림)를
확인하십시오. 에이전트를 재시작하면 첫 동기화가 끝날 때까지 이름이 없습니다.

어느 PV도 지정하지 않고 basename이 같은 디렉토리(`a/data`, `b/data`, 또는 볼륨
안의 `data`, `logs` 같은 애플리케이션 디렉토리)는 하나의 시계열이 됩니다. 그중
하나만 보고합니다. 리밋이 있는 것이 먼저이고, 그다음 사용률, 사용 바이트가 큰 것,
마지막으로 경로 순서가 앞선 것입니다. `nfs_quota_directories_total`과 warning,
exceeded 개수는 모두를 셉니다.

`namespace`는 Prometheus가 타깃에 붙이는 라벨이기도 합니다. 차트의
ServiceMonitor는 `honorLabels: true`
(`metrics.serviceMonitor.honorLabels`)를 설정하므로, claim이 있는 볼륨의
시계열에는 claim의 네임스페이스가 붙고 나머지 시계열은 에이전트의 네임스페이스를
유지합니다. 직접 작성한 scrape job에도 같은 결과를 얻으려면 `honor_labels: true`가
필요합니다. 없으면 claim의 네임스페이스는 `exported_namespace`가 되고
`namespace`는 에이전트의 것으로 남으며, 아래 recording rule은 모든 값을 그
네임스페이스로 합산합니다.

`metrics.prometheusRule.enabled=true`이면 claim 네임스페이스별 합계도 기록합니다.
claim이 없는 디렉토리는 제외합니다:
`namespace:nfs_quota_used_bytes:sum`, `namespace:nfs_quota_limit_bytes:sum`
(`sum by (namespace) (...{pvc!=""})`).

`nfs_quota_agent_pv_status{status,reason}`는 이 에이전트가 마지막으로 완료한
전체 동기화에서 직접 도달한 결과별 PV 수입니다. watch가 본 변경은 다음
동기화에 반영됩니다. `applied`: 제한이 적용 중. `failed`: 시도가 오류로
끝났거나(`reason`은 `nfs.io/quota-status-reason` 값), 이 에이전트가 제한했던
볼륨의 디렉토리가 사라짐. `pending`: 해당 회차에 판정 없음(경로 겹침을 확인할
수 없거나, XFS 블록 크기를 읽을 수 없거나, 디렉토리를 아직 측정하지 않음). 관리 대상이 아니거나, 이 노드에
디렉토리가 없거나, HA standby가 본 PV는 세지 않습니다. 예외로 NFS 경로가 없는
PV(share가 없는 CSI PV)는 모든 노드가 `failed`(`EnforcementFailed`)로 세므로 노드당
한 번씩 집계되며, 상태 어노테이션이 없으므로 에이전트 로그를 확인하십시오. 세
상태는 항상 노출되고, reason은 해당 PV가 있을 때만 나타납니다.

재시작하면 실제 실패가 사라질 수 있습니다. 디렉토리가 사라진 볼륨은 그 볼륨을
제한했던 에이전트 프로세스가 실행 중인 동안에만 셉니다. 재시작 후에는 어느 노드도
세지 않아, PV 어노테이션은 여전히 `failed`인데도 `NFSQuotaPVFailed`가 해제됩니다.

`nfs_quota_agent_limits_enforcement_checked`와
`nfs_quota_agent_limits_enforced`는 가장 최근 확인(전체 동기화마다 1회)을
나타냅니다. 그 확인에서 판정할 수 없으면 앞의 값은 0이고 뒤의 값은 샘플이
없습니다.

`metrics.prometheusRule.enabled=true`이면 차트가 다음 경보를 정의합니다:

| 경보 | 발생 조건 | 지속 시간 | 심각도 |
|---|---|---|---|
| `NFSQuotaUsageHigh` | 디렉토리가 제한의 90% 초과 | 5m | warning |
| `NFSQuotaUsageExceeded` | 디렉토리가 100% 이상 | 5m | critical |
| `NFSQuotaAgentDown` | 보고하는 에이전트가 없음 | 1m | critical |
| `NFSQuotaPVFailed` | `failed` PV가 있음(reason별) | 아래의 유지 시간 | warning |
| `NFSQuotaLimitsNotEnforced` | export가 제한을 강제하지 않음 | 5m | critical |
| `NFSQuotaEnforcementUnknown` | 최근 확인에서 제한 강제 여부를 판정하지 못함(HA standby 제외) | 아래의 유지 시간 | warning |
| `NFSQuotaSyncStale` | `syncStaleSeconds`(기본값: 동기화 주기 10회) 동안 성공한 전체 동기화가 없거나 아직 한 번도 없음(HA standby 제외) | 5m | warning |
| `NFSQuotaVerificationFailing` | 최근 15분 내 read-back 불일치 | 1m | warning |
| `NFSQuotaUsageSampleStale` | `syncStaleSeconds` 동안 완료된 사용량 샘플이 없거나 아직 한 번도 없음(HA standby 제외) | 5m | warning |
| `NFSQuotaLimitsUnknown` | 한도를 읽지 못함(HA standby 제외) | 15m | warning |

유지 시간은 `syncStaleSeconds` 설정 여부와 관계없이 300초와 동기화 주기 2회 중 큰
값입니다. `config.syncInterval`을 정수 h/m/s로 쓰지 않았다면 300초와
`syncStaleSeconds`의 1/5 중 큰 값입니다.

`events.enabled=true`이면 active 에이전트는 사용량 샘플마다, 디렉토리에 이름을 주는
PV(위 참조)에 사용량을 Event로도 알립니다. 그런 PV가 없거나 쿼터 리포트에 리밋이
없는 디렉토리에는 발행하지 않습니다. 임계값은 사용량 알림 2개와 같으며 설정할 수
없습니다. sampler는 메트릭 엔드포인트가 켜져 있을 때만 동작하므로(`--metrics-addr`가
비어 있지 않으면 켜짐) Event도 마찬가지입니다.

| Event | 유형 | 시점 | 메시지 |
|---|---|---|---|
| `QuotaNearLimit` | Normal | 사용량이 리밋의 90%를 넘을 때 | `Usage is above 90% of the quota limit of <limit>` |
| `QuotaExceeded` | Warning | 사용량이 100%에 도달할 때 | `Usage has reached the quota limit of <limit>` |

볼륨이 한 단계에 진입할 때 Event가 한 번 발행되고, 머무는 동안에는 발행되지
않습니다. 사용량이 85% 아래로 내려간 뒤에만 다시 발행 대상이 되므로 임계값 근처를
오르내려도 반복되지 않습니다. 리밋을 제거해도 다시 발행 대상이 되는데, 보고를 읽은
샘플 두 번이 연달아 리밋 없음으로 나와야 합니다. 리밋을 제거했다가 두 번째
샘플 전에 다시 설정하면 새로 알리지 않습니다. 임계값
근처에서 다시 100%에 도달한 볼륨은 최근 24시간 안에 `QuotaExceeded`를 보낸 적이
없으면 `QuotaExceeded`를 받습니다. 임계값을 계속 넘고 있으면 그 시점의 단계에 해당하는
Event를 24시간에 한 번 다시 발행합니다. 상태는 메모리에만 있어 재시작이나 HA
failover 뒤에는 여전히 임계값을 넘는 볼륨이 한 번 더 보고되며, 샘플당 최대 50건을
초과(exceeded) 볼륨부터 발행합니다. 같은 메시지를 동기화 주기 2회 안에 다시 넘으면
recorder의 중복 제거에 의해 억제됩니다.

`nfs_quota_agent_reconcile_phase_duration_seconds{phase}`는 1ms–5s 버킷(+Inf 포함), `_sum`, `_count`를 제공하는 히스토그램입니다. 고정 phase는 `lock_wait`(전역 뮤텍스 대기), `apply`(프로젝트 파일 쓰기/fsync와 쿼터 명령), `verify`(read-back 명령), `status_update`(클라이언트 제한 대기를 포함한 PV 어노테이션 GET/UPDATE와 기존 오류 처리), `other`(감사 로그·이벤트 큐 등록 등 잠금 안의 나머지 작업)입니다. 성공·실패한 watch reconcile마다 모든 phase를 한 번 기록하며, 캐시 적중 등으로 생략한 phase는 0입니다. HA 대기와 전체 동기화는 제외합니다. 큐가 등록 시각을 저장하지 않아 큐 대기 시간은 제공하지 않습니다. 비동기 Event 전송과 잠금 획득 전 작업도 제외합니다. 이 히스토그램과 마지막 사용량 샘플의 출력은 scrape마다 갱신되며 나머지 메트릭의 30초 캐시는 유지됩니다.

Prebound E2E phase 2는 히스토그램 차이를 `phase_seconds_total`, `phase_seconds_mean`, `phase_time_share`, `reconciles_counted`로 보고합니다. 비율의 분모는 버스트 경과 시간이 아닌 phase 시간의 합입니다. 해당 scrape 구간의 다른 PV·재시도·캐시 적중도 포함합니다. scrape/시계열 누락이나 카운터 초기화는 null로 보고하며 단계 실패로 처리하지 않습니다.

## 사용 예시

### csi-driver-nfs 사용 (권장)

[csi-driver-nfs](https://github.com/kubernetes-csi/csi-driver-nfs)는 Kubernetes에서 권장하는 NFS 프로비저너입니다. CSI 표준을 따르며 VolumeSnapshot을 지원합니다.

```bash
# csi-driver-nfs용 에이전트 설정
helm install nfs-quota-agent oci://ghcr.io/dasomel/charts/nfs-quota-agent \
  --version 0.7.2 \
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
helm install nfs-quota-agent oci://ghcr.io/dasomel/charts/nfs-quota-agent \
  --version 0.7.2 \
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
---
# StorageClass는 추가 AND selector입니다. 바인딩된 PV의 spec에서만 읽으며
# StorageClass 오브젝트나 추가 RBAC는 쓰지 않습니다.
apiVersion: quota.nfs.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: team-a-nfs-csi
  namespace: team-a
spec:
  selector:
    storageClassNames: [nfs-csi]
  maxQuota: 50Gi
  enforceMax: true
```

컨트롤러가 실제로 해석한 결과 확인:

```bash
kubectl get quotapolicy -n team-a
kubectl get quotapolicy team-a-default -n team-a -o yaml   # status.conditions, .status.failingClaims, .status.driftedClaims
```

`status.conditions`는 `Ready`, `Applied`, `Degraded`, `Drifted`, `LimitRangeConflict`와, class 제한 정책의 경우 `StorageClassBinding`을 보고합니다 — 각각의 의미와 고정된 `reason` 어휘는 `docs/quotapolicy-design.md` §5를 참고하세요.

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

### 자체 이미지 빌드 및 푸시

```bash
make docker-build docker-push REGISTRY=your-registry.io VERSION=dev
# 또는 멀티 아키텍처
make docker-buildx REGISTRY=your-registry.io VERSION=dev

helm install nfs-quota-agent ./charts/nfs-quota-agent \
  --namespace nfs-quota-agent --create-namespace \
  --set image.repository=<your-image-repository> \
  --set image.tag=dev
```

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

PV 상태 원인, 알림, 이벤트는 [문제 해결 가이드](docs/troubleshooting_ko.md)를 참고하십시오.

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

### PV가 원인 `UnsafePath`로 `failed`인 경우

PV가 export 안의 실제 디렉토리를 가리키게 하십시오. export 자체가 아니어야 하고, `..`가 없어야 하며, export 아래에 심볼릭 링크가 없어야 합니다. base 경로 자체(`config.nfsBasePath` / `--nfs-base-path`)는 심볼릭 링크여도 됩니다. 그 아래 요소만 확인합니다. 에이전트 로그에 경로와 원인이 남습니다.

### PV가 원인 `PathOverlap`으로 `failed`인 경우

PV 디렉토리가 다른 Bound PV의 디렉토리를 포함하거나, 경로가 `config.nfsServerPath` 아래에 있지 않아 마지막 요소가 다른 PV의 디렉토리에 매핑된 경우입니다. 에이전트 로그에 상대 PV와 두 경로가 남습니다. 볼륨마다 다른 볼륨의 상위가 아닌 디렉토리를 주거나 `config.nfsServerPath`를 바로잡으십시오. 어떤 PV가 basename 매핑으로 이미 적용된 디렉토리를 다른 PV가 직접 지정해도 넘겨받지 않습니다. XFS / ext4에서는 basename PV가 `PathOverlap`이 되고 기존 리밋을 유지하며, 직접 지정한 PV는 basename PV를 삭제하거나 다른 경로로 바꿀 때까지 `failed`(`EnforcementFailed`)로 남습니다(Btrfs에서는 직접 지정한 PV의 리밋이 기존 리밋을 대체합니다). 경로가 서버 경로 아래에 있고 이 노드에 존재하는 `hostPath` 또는 `local` PV는 다른 노드용이더라도 다른 볼륨으로 계산합니다. 겹침이 사라지면 다음 동기화에서 적용됩니다. 거부된 PV 안쪽의 볼륨은 계속 적용됩니다(거부 직후 에이전트가 한 번 더 적용합니다). 다른 PV는 Bound이고 디렉토리가 노드에 있을 때 계산하며, 삭제 중인 PV도 Bound인 동안은 계산합니다. 따라서 어떤 볼륨의 디렉토리 안에 PV를 만들면 그 볼륨은 `PathOverlap`이 됩니다. 기존 리밋은 남지만 크기를 바꿀 수 없고, 리밋이 없던 볼륨은 리밋을 받지 못합니다. 감지하지 못하는 경우는 [docs/security.md](docs/security.md)에 있습니다. 거부된 PV에 이전에 설정한 리밋은 직접 제거할 때까지 남습니다([XFS / ext4](#에이전트의-모든-리밋-제거-xfs와-ext4), [Btrfs](#btrfs의-리밋-제거)).

### `applied` PV에 `UsageAboveLimit` 이벤트가 있는 경우

리밋은 적용 중이지만, 적용 시점에 디렉토리가 이미 리밋보다 많은 데이터를 담고 있었습니다. 새 쓰기는 실패할 것으로 예상됩니다(ext4에서 root로 쓰는 경우는 예외). 볼륨의 공간을 비우거나 PVC 용량을 늘리십시오. 이벤트와 로그(`Quota limit applied below current usage`)는 리밋을 적용하거나 다시 적용할 때만 남으며, 현재 사용량은 대시보드에서 확인합니다. [data already in the directory](docs/integration-contract.md#data-already-in-the-directory)를 참고하십시오.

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

## 문서

[문서 색인](docs/README.md)을 참고하십시오.

## 라이선스

Apache License, Version 2.0 하에 라이선스됩니다. 자세한 내용은 [LICENSE](LICENSE)와 [NOTICE](NOTICE)를 참조하세요. 서드파티 Go 모듈 라이선스 목록은 [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md)에 있으며 `make license`로 재생성합니다. SBOM 생성: `make sbom`.

## 기여

기여를 환영합니다! 이슈와 풀 리퀘스트를 자유롭게 제출해 주세요.
