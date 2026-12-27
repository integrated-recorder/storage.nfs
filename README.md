# Integrated Recorder · NFSv3 Storage Provider

Linux amd64 및 arm64용 공식 저장소 플러그인입니다. Core와 별도 프로세스로 실행되며 Docker에 마운트 권한이나 호스트 소켓을 추가하지 않습니다.

## 설정

1. 관리자 계정으로 **플러그인**에서 Registry를 새로 고친 뒤 **NFSv3**를 설치합니다.
2. **저장소**에서 NFSv3 저장소를 추가하고 아래 값을 저장합니다.
3. 연결 시험을 실행합니다. 신규 빈 보관소는 기본 저장소로 활성화할 수 있습니다. 기존 녹화가 있으면 아래 전환 절차를 따릅니다.

| 필드 | 예시 | 의미 |
| --- | --- | --- |
| 서버 | `192.168.1.20` | 사설 IPv4 또는 해당 주소 하나로 해석되는 호스트 이름. 포트와 스킴은 입력하지 않습니다. |
| 내보내기 경로 | `/volume1/recordings` | NAS가 NFS로 제공하는 절대 경로입니다. 컨테이너의 `/data/recordings`와 다를 수 있습니다. |
| 하위 폴더 | `recorder` | 내보내기 경로 아래에 이미 있는 상대 경로입니다. 그 자체가 녹화 루트면 비워 둡니다. |

예를 들어 기존 Docker 볼륨의 서버가 `192.168.1.20`이고 장치가 `:/volume1/recordings`라면 서버와 내보내기 경로를 위 표처럼 지정하고 하위 폴더는 비웁니다.

## 기존 storage.local 녹화 전환

- 기존 볼륨, 설정, 애플리케이션 데이터 및 백업을 보존합니다. 경로를 바꿔 복사하거나 초기화하는 기능은 없습니다.
- 동일 보관소 전환 기능을 지원하는 Core에서만 진행합니다. v0.2.2의 일반 활성화는 기존 녹화를 보호하기 위해 전환을 거부합니다.
- 기존 마운트를 유지하고 녹화와 쓰기 작업을 종료합니다. 다른 노드나 도구가 같은 보관소에 쓰지 않도록 합니다.
- 같은 내보내기와 폴더를 지정한 뒤 저장소 화면에서 동일 보관소 확인과 전환을 실행합니다. 검증이 실패하면 기존 경로와 권한부터 확인합니다. 기존 저장소나 파일을 삭제하지 않습니다.
- 전환 후 이전 녹화와 VOD 재생을 확인합니다. 기존 마운트를 통한 복귀도 동일 보관소 확인이 필요합니다. 기존 Docker 볼륨을 계속 사용하는 동안에는 그 볼륨의 마운트 가능 여부가 컨테이너 시작에 영향을 줍니다.

## 네트워크와 권한

- 신뢰하는 전용 네트워크 또는 보호된 터널 안에서 사용하세요. AUTH_SYS는 암호화나 강한 사용자 인증을 제공하지 않습니다. 인터넷에 공개하지 마세요.
- 같은 서버의 TCP 111(rpcbind), mountd(1024 이상), TCP 2049(NFSv3)가 필요합니다. 사설 IPv4, 공유 주소 대역 및 루프백을 지원합니다. NFSv4, IPv6 및 Kerberos 전용 서버는 지원하지 않습니다.
- 프로세스의 실제 실행 UID/GID(기본 Docker 설치는 10001/10001)와 최대 16개 보조 그룹을 사용합니다. 읽기, 목록 조회, 디렉터리 생성, 쓰기, 이름 변경과 삭제가 허용된 전용 경로를 준비하세요. root 권한은 필요하지 않습니다.
- 실행 중 서버가 파일 핸들을 무효화하면 다음 요청에서 같은 주소와 같은 루트인지 확인합니다. 변경된 경우 쓰기를 중단합니다. NAS 복구 후 서버와 실제 내보내기 경로를 다시 확인하세요.
- 예약 출발지 포트를 요구하는 서버라면 실행 환경과 네트워크에서 해당 포트를 사용할 수 있어야 합니다. 접근 허용 대상을 확대하거나 컨테이너에 특권을 부여하지 마세요.
- 심볼릭 링크와 여러 하드 링크가 있는 파일은 지원하지 않습니다. 선택한 경로를 가리키는 내보내기를 유지하고 단일 기록자 규칙을 지키세요.

## Implementation and verification

The provider uses Storage Provider Protocol v1 and implements a small TCP [ONC RPC](https://www.rfc-editor.org/rfc/rfc5531) and [NFSv3](https://www.rfc-editor.org/rfc/rfc1813) client. It requires FILE_SYNC replies and publishes same-directory temporary files with RENAME. A lost mutation reply is reported as a failure and never replayed automatically. Recording objects and private keys use storage.local's on-disk paths.

Run `go test -race ./...`, `go vet ./...` and `go build ./cmd/integrated-recorder-storage-nfs`. Hosted Ubuntu CI runs the pinned Core runner and an independent kernel mount in a disposable loopback namespace. Never run the server fixture on a NAS or production host. See [NOTICE](NOTICE) and [LICENSE](LICENSE).
