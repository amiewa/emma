# syntax=docker/dockerfile:1

FROM golang:1.23 AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/emma ./cmd/emma

# distroless の最終ステージにはシェルが無く RUN mkdir/chown が使えないため、
# 状態ディレクトリはビルドステージ側で作成し、所有権を付けて丸ごとコピーする。
# STATE_DIR（docker-compose.yml で /var/lib/emma/state を指定）に名前付き
# ボリュームを初回マウントする際、Docker はこの既存ディレクトリの内容と所有権を
# ボリュームへコピーするため、nonroot ユーザーでの atomic write が可能になる。
RUN mkdir -p /out/state

FROM gcr.io/distroless/static-debian12:nonroot
ENV TZ=Asia/Tokyo
WORKDIR /app

COPY --from=build /out/emma /app/emma
COPY --from=build --chown=nonroot:nonroot /out/state /var/lib/emma/state

USER nonroot:nonroot
ENTRYPOINT ["/app/emma"]
