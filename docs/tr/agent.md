# Agent

[English](../agent.md) · **Türkçe**

`cmd/agent` bir worker süreci başlatır. Agent server'a WebSocket ile bağlanır, atanan job'ları [Docker runner](runner.md) ile çalıştırır, logları anlık olarak server'a gönderir ve sonucu raporlar. Asıl mantık `internal/agent` paketindedir.

## Çalıştırma

```bash
CISID_SERVER_URL=ws://localhost:8080/agent/ws CISID_AGENT_NAME=worker-1 go run ./cmd/agent
```

| Değişken | Varsayılan | Açıklama |
|---|---|---|
| `CISID_SERVER_URL` | `ws://localhost:8080/agent/ws` | Server'ın agent endpoint'i (`ws://` ya da `wss://`) |
| `CISID_AGENT_NAME` | hostname | Server'a bildirilen ad (`X-Cisid-Agent` başlığı ve `agent_hello`) |
| `CISID_AGENT_LABELS` | yok | Agent'ın sunduğu etiketler, virgülle ayrılmış, ör. `arm64,gpu`. Yalnızca `labels`'ının hepsine sahip olduğu job'ları çalıştırır ([pipeline.md](pipeline.md#etiketler)). |
| `CISID_AGENT_TOKEN` | — | Server'ın istediği agent token'ı. `Authorization: Bearer` başlığıyla gönderilir. Virgülle ayrılmış bir liste verilirse ilki gönderilir. |
| `CISID_SERVER_CA_FILE` | — | `wss://` için güvenilecek PEM CA dosyası (ör. kendinden imzalı ya da şirket içi CA) |
| `CISID_STEP_MEMORY` | — | Her adım ve servis container'ı için bellek limiti (`512m`, `2g`). Swap kullanılamaz, limiti aşan container öldürülür. |
| `CISID_STEP_CPUS` | — | Container başına CPU limiti (`2`, `0.5`) |
| `CISID_STEP_PIDS` | `4096` | Container başına süreç limiti (fork bomb koruması) |
| `OTEL_EXPORTER_OTLP_ENDPOINT` vb. | — | Trace'lerin gönderileceği OTLP/HTTP collector. Verilmezse trace kapalıdır ([tracing.md](tracing.md)). |
| `DOCKER_HOST` vb. | Docker varsayılanı | Docker daemon bağlantısı (`client.FromEnv`) |

`SIGINT` / `SIGTERM` graceful shutdown başlatır (aşağıya bak).

Agent'ı container olarak çalıştırmak için [deployment.md](deployment.md).

## Protokol

Her mesaj bir JSON zarfıdır. Tipler `pkg/models/protocol.go` dosyasındadır.

```json
{"id": 17, "type": "<mesaj tipi>", "payload": { ... }}
```

`id` sadece agent'ın gönderdiği `job_log`, `job_step`, `job_result` ve `job_rejected` mesajlarında bulunur (bkz. [Onaylı teslim](#onaylı-teslim)).

| Tip | Yön | Payload |
|---|---|---|
| `agent_hello` | agent → server | `{"name":"worker-1","capacity":1,"running_job_id":42,"labels":["arm64"]}`, her bağlantıda ilk mesaj. `running_job_id`: elindeki ya da sonucu henüz gönderilmemiş job (yoksa alan yazılmaz) |
| `job_assigned` | server → agent | `{"job_id":42,"steps":[{"name":"test","image":"golang:1.25","commands":["go test ./..."],"env":{},"secrets":{},"timeout_seconds":600,"depends_on":[0]}],"services":[{"name":"postgres","image":"postgres:18-alpine","env":{}}],"trace_parent":"00-..."}`. `trace_parent` yalnızca server trace üretiyorsa vardır ([tracing.md](tracing.md)) |
| `job_rejected` | agent → server | `{"job_id":43,"reason":"agent busy"}` |
| `job_log` | agent → server | `{"job_id":42,"step":0,"stream":"stdout","seq":17,"data":"ok ...\n"}` |
| `job_step` | agent → server | Adım başlarken `{"job_id":42,"step":1,"state":"running","started_at":"..."}`, biterken `success`, `failed` ya da `canceled` ile birlikte `exit_code` ve `finished_at`. Bu tipi bilmeyen server'lar onaylar ve yok sayar. |
| `job_result` | agent → server | `{"job_id":42,"status":"failed","exit_code":3,"failed_step":0,"error":"...","steps":[{"state":"success",...},{"state":"failed",...}]}`. `steps` her adımın nasıl gittiğini tekrarlar (hiç başlamayanlar `skipped`) ve `job_step` ile bildirilenlerin yerine geçer |
| `job_cancel` | server → agent | `{"job_id":42}`. Job'u durdur, sonucu `canceled` ve `canceled by request` olarak raporla |
| `ack` | server → agent | `{"id":17}`. 17 ve öncesindeki bütün mesajlar işlendi |
| `server_closing` | server → agent | `{}`. Server kapanıyor: agent göndermeyi bırakır ve bağlantıyı kendisi kapatır (bkz. [hub.md](hub.md#graceful-shutdown)) |

`seq` her job içinde 1'den başlar ve gönderilme sırasıyla her log parçasında bir artar. `data` bir adımın çıktısından bir parçadır, genellikle birçok satır içerir: çıktı, gönderilmeden önce en fazla 200 ms ya da 8 KiB boyunca biriktirilir.

## Job yürütme

- **Artifact'lar:** `artifacts` adımı saklanacak dosyaların tar akışını stdout'una yazar. Agent bunu loglamaz: her dosyayı gelir gelmez server'a `PUT /agent/jobs/{id}/artifacts/{name}` ile yükler; WebSocket uç noktasının adresinden HTTP(S) üzerinden, token'ı ve `X-Cisid-Agent`'taki adıyla. Server yalnızca o agent'ta çalışan job'un dosyalarını kabul eder. Reddedilen yükleme adımı kırar ([pipeline.md](pipeline.md#artifactlar)).

- Agent aynı anda **bir** job çalıştırır. Meşgulken gelen atamaya `job_rejected` döner. Kapanış sırasında gelen atamaya da `job_rejected` döner, sebep `"agent shutting down"` olur.
- Atamada servis varsa agent önce job'a özel bir Docker ağı oluşturur ve servisleri bu ağda, adlarını host adı olarak kullanarak başlatır. Adımlar aynı ağda çalışır. Job bitince servisler ve ağ silinir ([pipeline.md](pipeline.md#servisler)).
- Adımlar sırayla çalışır ve ilk başarısız adımda durulur.
- Her job'a özel bir Docker volume oluşturulur (`cisid-job-<id>-<rastgele>`). Volume tüm adımlarda `/workspace` yoluna bağlanır ve çalışma dizini olarak kullanılır. Job bitince volume silinir.
- Container'lar, ağlar ve workspace volume'ları `io.cisid.fleet` (server adresinin ve token'ın özeti), `io.cisid.agent` ve `io.cisid.job` etiketlerini taşır. Öldürülen bir agent (elektrik kesintisi, `SIGKILL`) temizlik yapamaz ve adımı hâlâ çalışıyor olabilir. Bu yüzden agent, bağlanmadan önce Docker makinesinde kendi filosunu ve adını taşıyan her şeyi, bir job başlamadan önce de o job'un filodaki herhangi bir agent'tan kalan eski çalışmasını siler. Böylece deploy gibi bir adım, aynı makinede kendi eski kopyasıyla yan yana çalışmaz. Aynı Docker makinesindeki agent'lara farklı adlar verin.
- Komutlar tek bir shell script olarak çalıştırılır: `/bin/sh -c "set -ex\n<komutlar>"`. Böylece ilk hatalı komutta durulur ve her komut çalışmadan önce stderr'a yazılır.
- Adımın istediği secret'lar ortam değişkeni olarak eklenir ve adımın çıktısında `***` ile maskelenir ([secrets.md](secrets.md#loglarda-maskeleme)).
- Her adıma şu ortam değişkenleri eklenir: `CI=true`, `CISID=true`, `CISID_JOB_ID`, `CISID_STEP`. Bunları adımın kendi `env` alanı ezemez.
- `timeout_seconds` runner'ın `Step.Timeout` alanına aktarılır.

| Sonuç | `status` | `exit_code` | `error` |
|---|---|---|---|
| Tüm adımlar 0 ile bitti | `success` | 0 | - |
| Bir adım 0 dışı kodla bitti | `failed` | adımın kodu | - |
| Runner hatası (pull, timeout, ...) | `failed` | -1 | hata mesajı |
| Geçersiz atama (adım, image ya da komut yok) | `failed` | -1 | `invalid job ...` |
| Agent kapatıldı | `canceled` | -1 | `context canceled` |

## Bağlantı ve yeniden bağlanma

- Bağlantı koparsa ya da kurulamazsa agent **exponential backoff + jitter** ile tekrar dener. Bekleme süresi 1 sn'den başlar, her denemede ikiye katlanır ve en fazla 1 dk olur. Gerçek bekleme `[d/2, d]` aralığında rastgele seçilir.
- Başarılı bir bağlantıdan sonra backoff sıfırlanır.
- Job'lar bağlantıya değil agent'ın yaşam süresine bağlıdır. Bağlantı koparsa çalışan job devam eder.
- Giden mesajlar bağlantılar arasında yaşayan bir **outbox**'ta bekler. Kopukluk sırasında üretilen loglar ve sonuçlar yeniden bağlanınca gönderilir.
- Outbox en fazla 8 MiB **log** parçası tutar. Dolduğunda agent, server eski parçaları alana kadar adımın çıktısını okumayı bırakır. Hiçbir şey kaybolmaz ve adım yavaşlamaz: Docker, container'ın çıktısını okunana kadar diskte tutar. Bir adım ancak çıktısı okununca biter; server uzun süre yoksa çok log basan bir job onu bekler. Diğer mesajların (**sonuçlar**, adım değişiklikleri) yeri ayrıdır.
- Bir adımın logu 10 MiB'a kadar eksiksiz saklanır. Bunun ötesinde basılanların son 1 MiB'ı saklanır, çünkü hatalar sonda görünür; `cisid:` ile başlayan bir satır ne kadarının çıkarıldığını söyler.

## Onaylı teslim

- Agent her mesaja, gönderdiği anda artan bir `id` verir. Bu yüzden `id` sırası gönderim sırasıyla aynıdır.
- Mesaj, server `ack` ile onaylayana kadar outbox'ta tutulur. `ack` kümülatiftir: `{"id":17}` 17 ve öncesindeki bütün mesajları onaylar.
- Bağlantı nasıl koparsa kopsun (ağ hatası, server çökmesi) onaylanmamış mesajlar yeni bağlantıda önce ve aynı `id` ile tekrar gönderilir.
- Server tekrarlara karşı güvenlidir:
  - Log parçaları `(job_id, seq)` anahtarıyla bir kez yazılır.
  - İkinci kez gelen sonuç ya da ret yok sayılır ve yine onaylanır.
- Sonucu henüz onaylanmamış job hello'da `running_job_id` olarak bildirilmeye devam eder.
- Kapanışta `FlushTimeout` boyunca bütün mesajların **onaylanması** beklenir.

`TestAgentSendsEveryLineOfABurst`, server başta hiçbir şeyi onaylamazken bir kerede 200.000 satır basar ve her byte'ın sırayla ulaştığını doğrular. `TestIntegrationLogsSurviveNetworkFailures`, 300 satırlık log akışı sırasında TCP bağlantısını üç kez keser ve her parçanın sırayla tam bir kez yazıldığını doğrular.

## Eşzamanlılık

| Goroutine | Görev | Ne zaman biter |
|---|---|---|
| executor | Job'ları sırayla çalıştırır | Agent context'i iptal edilince |
| writer | Bağlantıya yazan **tek** goroutine | Bağlantı kapanınca |
| reader | Mesajları okur, job'ları executor'a verir | Bağlantı kapanınca |
| flush | Kapanışta outbox'ı boşaltır, sonra bağlantıyı kapatır | Executor bitince |

Writer ve reader bir `errgroup` içinde çalışır. Biri hata verirse diğeri de durur.

## Graceful shutdown

1. Agent context'i iptal edilir (`SIGTERM`).
2. Çalışan adımın container'ı runner tarafından durdurulur: önce `SIGTERM`, grace period sonunda `SIGKILL`.
3. `canceled` sonucu outbox'a yazılır, workspace volume silinir.
4. Outbox en fazla `FlushTimeout` (10 sn) boyunca boşaltılır.
5. Bağlantı `1000 Normal Closure` ile kapatılır.

## Container izolasyonu

- Bütün adım ve servis container'ları `no-new-privileges` ile çalışır: setuid binary'ler container'ın başladığı yetkilerin ötesine geçemez. Container'lar hiçbir zaman `--privileged` başlatılmaz.
- `CISID_STEP_*` ile verilen limitler her container'a ayrı ayrı uygulanır. Süreç limiti varsayılan olarak 4096'dır.
- Bellek limitini aşan bir adım çekirdek tarafından öldürülür. Job `failed` olur, `exit_code` 137 ve `error` `out of memory: …` olarak görünür.
- Servisli job'lar kendi Docker ağında çalışır, diğer job'ların servislerine ulaşamaz.
- Agent Docker daemon'a tam erişimle çalışır, bu yüzden agent makinesi güvenilmeyen kodun koştuğu yer olarak düşünülmeli. Her agent'ı ayrı ve yalıtılmış bir makinede ya da VM'de çalıştırın.

## Kimlik doğrulama ve TLS

- Server'da `CISID_AGENT_TOKEN` tanımlıysa agent'lar aynı token'ı göstermeden bağlanamaz (`401`). Agent token reddedilirse loglar ve backoff ile denemeye devam eder, böylece server'da token değiştirildiğinde agent'ı yeniden başlatmak yeterli olur.
- Token ve secret'lar bağlantı üzerinden geçtiği için uzak server'lara `wss://` ile bağlanın. Agent, token'ı yerel olmayan bir adrese şifresiz `ws://` ile gönderiyorsa uyarır.
- Bütün agent'lar ortak bir token kullanır. Token'ı değiştirmek için server'a `yeni,eski` verin: ikisi de kabul edilir. Agent'lar `yeni`ye geçtikten sonra listeden `eski`yi çıkarın; eski token artık reddedilir. Agent'lar da listeyi alabilir ve ilk token'ı gönderir, böylece ikisi aynı secret'ı paylaşabilir.

## Bilinen sınırlamalar

- Başka bir Docker makinesinde ölen ve geri gelmeyen bir agent, adımını orada çalışır hâlde bırakır: job, lease dolunca başka yerde yeniden başlar ve eski adımı yalnızca o makinedeki bir agent durdurabilir.
- Agent 5 dakikadan (lease) uzun süre bağlanamazsa job'u başka bir agent'a verilir. Geri döndüğünde ilk job'un sonucu atılır (bkz. [hub.md](hub.md#canlılık-ve-lease)).

## Önbellek volume'ları

Atamada `cache` varsa agent her yol için `cisid-cache-<repo anahtarı>-<yol özeti>` adlı bir volume'u bütün adımlara bağlar ([pipeline.md](pipeline.md#önbellek)). Docker volume'u ilk kullanımda `cisid.cache` ve `cisid.cache.path` etiketleriyle oluşturur. Agent bu volume'ları silmez; job'lar arasında kalmaları amaçtır. Disk dolarsa etiketle temizlenebilir:

```bash
docker volume prune -a --filter label=cisid.cache
```

Kubernetes'te Docker-in-Docker sidecar'ının verileri pod'la birlikte silinir. Önbelleğin pod yeniden başlayınca da kalması için chart'ta `agent.docker.dind.persistence.enabled=true` verin.

## Testler

| Test | Senaryo |
|---|---|
| `TestAgentRunsAssignedJob` | İki adım; runner'a giden `Step`, log sırası ve `seq`, sonuç, volume temizliği |
| `TestAgentReportsFailedStep` | 0 dışı exit kodu, sonraki adım çalışmaz |
| `TestAgentReportsRunnerError` | Image pull hatası |
| `TestAgentFailsInvalidAssignment` | Adım, image ya da komut eksik |
| `TestAgentMountsCaches`, `TestAgentRejectsBadCaches` | Önbellek volume'larının adı, etiketi, salt okunur bağlanması; geçersiz anahtar ve yollar |
| `TestDockerIntegrationCache` | Gerçek Docker: sonraki job önbelleği bulur, salt okunur job yazamaz |
| `TestAgentRejectsJobWhileBusy` | İkinci atama reddedilir |
| `TestAgentReconnectsAfterConnectionLoss` | Server bağlantıyı kapatır, agent yeniden bağlanır |
| `TestAgentRetriesWhileServerUnavailable` | Handshake 3 kez 503 alır, 4. denemede bağlanır |
| `TestAgentDeliversResultAfterReconnect` | Kopukluk sırasında biten job'un sonucu yeni bağlantıdan gelir |
| `TestAgentShutdownCancelsRunningJob` | Kapanışta `canceled` sonucu gönderilir, `Run` temiz döner |
| `TestAgentIgnoresUnknownAndMalformedMessages` | Bozuk ya da bilinmeyen mesajlar agent'ı düşürmez |
| `TestAgentHelloReportsUndeliveredResult` | Sonucu gönderilememiş job, yeniden bağlanınca hello'da bildirilir |
| `TestAgentClosesConnectionWhenServerDrains` | `server_closing` gelince agent temiz kapatır ve yeniden bağlanır |
| `TestAgentResendsUnacknowledgedMessages` | Onaylanmamış log ve sonuç yeni bağlantıda aynı `id` ile tekrar gönderilir |
| `TestOutbox*` | Kümülatif ack, dolu outbox'ta logların beklemesi |
| `TestStepLog*` | Satırların biriktirilmesi, akış sırası, çok uzun logun başı ve sonu |
| `TestAgentSweepsBeforeItStarts` | Ölen bir agent'tan kalanların bağlanmadan ve job başlamadan önce silinmesi |
| `TestBackoff*` | Büyüme, üst sınır, overflow, jitter aralığı |
| `TestDockerIntegrationJob` | Gerçek Docker: adımlar workspace paylaşır, exit kodu raporlanır |

Server tarafı `httptest` ile kurulan gerçek bir WebSocket endpoint'idir. Runner `testify/mock` ile mock'lanır.

```bash
go test ./internal/agent/
```

```bash
CISID_DOCKER_TESTS=1 go test ./internal/agent/ -run Integration -v
```
