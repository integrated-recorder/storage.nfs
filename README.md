# Integrated Recorder · NFS Storage Provider

Linux amd64 및 arm64용 공식 저장소 플러그인입니다. Core와 별도 프로세스로 실행되며 Docker에 마운트 권한이나 호스트 소켓을 추가하지 않습니다.

## 설정

1. HTTPS로 Recorder에 로그인한 뒤 **플러그인**에서 Registry를 새로 고치고 **NFS**를 설치하거나 업데이트합니다.
2. **저장소 → 저장소 인스턴스 → 인스턴스 추가**에서 표시 이름을 정하고 **NFS**를 선택합니다. 서버가 지원하는 버전과 인증 방식을 아래 표에 따라 선택합니다.
3. 연결 시험을 실행합니다. 신규 빈 보관소는 기본 저장소로 활성화할 수 있습니다. 기존 녹화가 있으면 아래 전환 절차를 따릅니다.

| 필드 | 예시 | 의미 |
| --- | --- | --- |
| NFS version | `3`, `4.0`, `4.1`, `4.2` | 기존 v0.1.0 설정을 그대로 쓰면 NFSv3입니다. 선택한 버전으로 연결되지 않으면 작업을 중단합니다. |
| 서버 | `192.168.1.20` | 사설 IPv4 또는 해당 주소 하나로 해석되는 호스트 이름. 포트와 스킴은 입력하지 않습니다. |
| 내보내기 경로 | `/volume1/recordings` | NAS가 NFS로 제공하는 절대 경로입니다. 컨테이너의 `/data/recordings`와 다를 수 있습니다. |
| 하위 폴더 | `recorder` | 내보내기 경로 아래에 이미 있는 상대 경로입니다. 그 자체가 녹화 루트면 비워 둡니다. |
| Authentication | `sys` 또는 `krb5p` | 기본값은 AUTH_SYS입니다. Kerberos는 NFSv4에서만 선택합니다. |
| Kerberos user ID | `recorder@EXAMPLE.ORG` | 사용자와 realm을 함께 입력합니다. |
| Kerberos KDC | `kdc.example.org` | 계정의 Kerberos 인증 서버 이름 또는 사설 IPv4입니다. |
| Kerberos password | 화면에서 직접 입력 | 비밀 입력란입니다. 저장 후 조회할 수 없습니다. |

기존 Docker 볼륨의 서버가 `192.168.1.20`이고 장치가 `:/volume1/recordings`라면 서버와 내보내기 경로를 위 표처럼 지정하고 하위 폴더는 비웁니다.

## NFSv4와 Kerberos

- NFSv4 서버의 가상 루트에서 보이는 경로를 사용합니다. 같은 디렉터리가 NFSv3에서는 `/volume1/recordings`, NFSv4에서는 `/recordings`일 수 있습니다. 실제 경로를 서버에서 확인하세요.
- AUTH_SYS를 선택하면 Kerberos 세 필드를 비웁니다. Kerberos를 쓰려면 서버가 해당 인증 방식을 허용하고, KDC와 파일 서버에 계정 및 서비스가 등록되어 있어야 합니다. 일반 NAS 관리 계정만으로는 인증되지 않습니다.
- 서버에는 IP 대신 서비스 이름과 일치하는 FQDN(예: `nas.example.org`)을 입력하세요. 서비스 주체 예시는 `nfs/nas.example.org@EXAMPLE.ORG`입니다. 이 버전은 단일 realm, AES128/256 및 명시한 KDC 한 곳을 사용합니다. 시간 동기화와 계정의 서버 측 UID/GID 매핑을 확인하세요. 티켓 발급이 성공해도 매핑이나 폴더 쓰기 권한이 없으면 연결 검사가 실패합니다.
- `krb5`는 인증, `krb5i`는 인증과 무결성, `krb5p`는 인증과 무결성 및 데이터 암호화를 제공합니다. 서버에서 지원한다면 **krb5p**를 권장합니다. 인증 실패 시 인증 방식을 낮추지 않습니다.
- 비밀번호는 Core가 비밀 설정으로 분리해 접근 권한이 제한된 설정 파일(0600)에 보관합니다. 디스크 암호화는 별도로 구성하고 데이터 디렉터리와 백업을 보호하세요. 플러그인은 프로세스 메모리에서 티켓을 받고 운영체제 티켓 파일을 사용하지 않습니다.
- Core v0.2.7에서는 새 빈 저장소의 인증 및 활성화를 사용할 수 있습니다. 해당 버전은 비밀번호가 있는 NFS의 용량 표시·기존 보관소 인계·녹화 중 플러그인 교체를 지원하지 않으며, NFSv4 AUTH_SYS의 용량 조회에도 버전 설정을 전달하지 않습니다. 이전 Core에서 용량 수치를 기준으로 이전을 결정하지 마세요.
- 플러그인 업데이트는 기존 NFSv3 설정을 자동으로 v4로 바꾸지 않습니다. 데이터가 있는 저장소의 접속 방식을 바꿀 때는 활성 녹화를 끝내고 백업과 복귀 경로를 유지하세요. Core가 인계를 허용하지 않으면 전환을 강제하지 마세요.

## 기존 storage.local 녹화 전환

- 기존 볼륨, 설정, 애플리케이션 데이터 및 백업을 보존합니다. 경로를 바꿔 복사하거나 초기화하는 기능은 없습니다.
- 동일 보관소 전환 기능을 지원하는 Core에서만 진행합니다. v0.2.2의 일반 활성화는 기존 녹화를 보호하기 위해 전환을 거부합니다.
- 기존 마운트를 유지하고 녹화와 쓰기 작업을 종료합니다. 다른 노드나 도구가 같은 보관소에 쓰지 않도록 합니다.
- 같은 내보내기와 폴더를 지정한 뒤 저장소 화면에서 동일 보관소 확인과 전환을 실행합니다. 검증이 실패하면 기존 경로와 권한부터 확인합니다. 기존 저장소나 파일을 삭제하지 않습니다.
- 전환 후 이전 녹화와 VOD 재생을 확인합니다. 기존 마운트를 통한 복귀도 동일 보관소 확인이 필요합니다. 기존 Docker 볼륨을 계속 사용하는 동안에는 그 볼륨의 마운트 가능 여부가 컨테이너 시작에 영향을 줍니다.

## 네트워크와 권한

- 신뢰하는 전용 네트워크 또는 보호된 터널 안에서 사용하세요. AUTH_SYS는 암호화나 강한 사용자 인증을 제공하지 않습니다. 인터넷에 공개하지 마세요.
- NFS는 TCP 2049를 사용합니다. v3에는 같은 서버의 TCP 111(rpcbind)과 mountd(1024 이상), Kerberos에는 KDC의 TCP 88이 추가로 필요합니다. 사설 IPv4, 공유 주소 대역 및 루프백을 지원합니다. 각 이름은 허용된 IPv4 주소 하나로만 해석되어야 합니다. IPv6, 도메인 간 위임, pNFS 및 다른 서버로의 리다이렉트는 지원하지 않습니다.
- AUTH_SYS는 프로세스의 실제 실행 UID/GID(기본 Docker 설치는 10001/10001)와 최대 16개 보조 그룹을 사용합니다. 읽기, 목록 조회, 디렉터리 생성, 쓰기, 이름 변경과 삭제가 허용된 전용 경로를 준비하세요. root 권한은 필요하지 않습니다.
- 실행 중 서버가 파일 핸들을 무효화하면 다음 요청에서 같은 주소와 같은 루트인지 확인합니다. 변경된 경우 쓰기를 중단합니다. NAS 복구 후 서버와 실제 내보내기 경로를 다시 확인하세요.
- 예약 출발지 포트를 요구하는 서버라면 실행 환경과 네트워크에서 해당 포트를 사용할 수 있어야 합니다. 접근 허용 대상을 확대하거나 컨테이너에 특권을 부여하지 마세요.
- 심볼릭 링크와 여러 하드 링크가 있는 파일은 지원하지 않습니다. 선택한 경로를 가리키는 내보내기를 유지하고 단일 기록자 규칙을 지키세요.

## Implementation and verification

The provider uses Storage Provider Protocol v1 and implements a small TCP [ONC RPC](https://www.rfc-editor.org/rfc/rfc5531) and [NFSv3](https://www.rfc-editor.org/rfc/rfc1813) client. NFSv4 uses [go-nfs](https://github.com/PlakarKorp/go-nfs) and [go-krb5](https://github.com/go-krb5/krb5) for TCP and RPCSEC_GSS. The provider requires FILE_SYNC replies and publishes same-directory temporary files with RENAME. A lost mutation reply is reported as a failure and never replayed automatically. Recording objects and private keys use storage.local's on-disk paths.

Run `go test -race ./...`, `go vet ./...` and `go build ./cmd/integrated-recorder-storage-nfs`. Hosted Ubuntu CI runs Linux kernel NFS, MIT Kerberos and the pinned Core conformance runner in disposable loopback namespaces. It tests all version/authentication pairs, a privacy-only export, incorrect credentials, the published v0.1.0 archive layout and the Core web UI in Chromium. Never run the server fixture on a NAS or production host. See [NOTICE](NOTICE) and [LICENSE](LICENSE).
