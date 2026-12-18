FROM debian:forky-slim
RUN apt-get update -q && apt-get install -y -q --no-install-recommends strace procps && rm -rf /var/lib/apt/lists/*
