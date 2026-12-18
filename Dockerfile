FROM golang:1.23-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /tfbraid ./cmd/tfbraid || true

FROM alpine:3.24
RUN apk add --no-cache ca-certificates curl unzip \
 && curl -fsSL https://releases.hashicorp.com/terraform/1.9.8/terraform_1.9.8_linux_amd64.zip -o /tmp/tf.zip \
 && unzip /tmp/tf.zip -d /usr/local/bin && rm /tmp/tf.zip
COPY --from=build /tfbraid /usr/local/bin/tfbraid
ENTRYPOINT ["tfbraid"]
