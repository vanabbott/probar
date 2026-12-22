# syntax=docker/dockerfile:1.7

FROM golang:1.22-alpine AS build
WORKDIR /src

# Copy module files first so the download layer caches independently
# of source changes.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY *.go seed_program.json ./
COPY workout ./workout
COPY cmd ./cmd

# Optional: build args for version metadata. Remove these three ARG lines
# and the -ldflags flag below if your code doesn't have version vars.
ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_TIME=unknown

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build \
      -o /app .

# The coaching job, run by the CronJob in the chart. A separate package, so the
# web binary above links none of it, but the same image — one build, and the
# coach can never drift from the API version it reads.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build \
      -o /coach ./cmd/coach

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /app /app
COPY --from=build /coach /coach
# The coaching policy is read at runtime from here (COACH_PROMPT_PATH), not
# embedded, so coach/PROMPT.md stays the single source of truth for both the
# interactive /coach skill and this job.
COPY coach/PROMPT.md /etc/coach/PROMPT.md
EXPOSE 8080
ENTRYPOINT ["/app"]