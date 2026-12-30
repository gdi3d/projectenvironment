FROM golang:1.24
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /out/prjenv .
COPY ./project-harness-auth/*.go ./project-harness-auth/
RUN CGO_ENABLED=0 go build -trimpath -o /out/project-harness-auth/bin/prjauth ./project-harness-auth
