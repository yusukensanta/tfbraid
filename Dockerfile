FROM golang:1.27-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /tfbraid ./cmd/tfbraid

FROM alpine:3.25
RUN apk add --no-cache ca-certificates curl unzip \
 && curl -fsSL https://releases.hashicorp.com/terraform/1.9.8/terraform_1.9.8_linux_amd64.zip -o /tmp/tf.zip \
 && unzip /tmp/tf.zip -d /usr/local/bin && rm /tmp/tf.zip
COPY --from=build /tfbraid /usr/local/bin/tfbraid
ENTRYPOINT ["tfbraid"]
