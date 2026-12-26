FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /ccm ./cmd/wx-one-cloud-controller-manager

FROM gcr.io/distroless/static:nonroot
COPY --from=build /ccm /wx-one-cloud-controller-manager
ENTRYPOINT ["/wx-one-cloud-controller-manager"]
