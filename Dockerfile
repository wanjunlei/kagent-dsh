# Runtime is pinned to the same Node image already verified by the DSH PoC.
FROM docker.io/library/node@sha256:4bd6219054c8bebcd26a66bfd8ca0bd6e1024b4b97474c59bb7ee3bbcbef4fe8
LABEL org.opencontainers.image.source="https://github.com/wanjunlei/kagent-dsh" \
      org.opencontainers.image.licenses="Apache-2.0"
WORKDIR /opt/dsh
COPY package.json package-lock.json ./
RUN npm ci --ignore-scripts --no-audit --no-fund \
    && npm cache clean --force
COPY deploy/fetch-debs.mjs /opt/dsh/.fetch-debs.mjs
ARG DSH_BUILD_DOWNLOAD_PROXY=false
RUN node -e 'require("fs").writeFileSync("/tmp/node-ca.pem",require("tls").rootCertificates.join("\n"))' \
    && sed -i 's|http://deb.debian.org|https://mirrors.aliyun.com|g' /etc/apt/sources.list.d/debian.sources \
    && case "$DSH_BUILD_DOWNLOAD_PROXY" in true|false) ;; *) exit 1 ;; esac \
    && if [ "$DSH_BUILD_DOWNLOAD_PROXY" = true ]; then apt-get -o Acquire::https::CaInfo=/tmp/node-ca.pem update; else apt-get -o Acquire::https::CaInfo=/tmp/node-ca.pem -o Acquire::http::Proxy=false -o Acquire::https::Proxy=false update; fi \
    && apt-get --print-uris --yes --no-install-recommends install bubblewrap=0.8.0-2+deb12u1 git=1:2.39.5-0+deb12u3 poppler-utils=22.12.0-2+deb12u3 ffmpeg=7:5.1.9-0+deb12u1 openssl=3.0.22-1~deb12u2 ca-certificates=20250419~deb12u2 python3=3.11.2-1+b1 python3-minimal=3.11.2-1+b1 tesseract-ocr=5.3.0-2 tesseract-ocr-eng=1:4.1.0-2 tesseract-ocr-chi-sim=1:4.1.0-2 libreoffice-core=4:7.4.7-1+deb12u14 libreoffice-writer=4:7.4.7-1+deb12u14 libreoffice-calc=4:7.4.7-1+deb12u14 libreoffice-impress=4:7.4.7-1+deb12u14 libpocketsphinx3=0.8+5prealpha+1-15 pocketsphinx-en-us=0.8+5prealpha+1-15 > /tmp/deb-uris \
    && node /opt/dsh/.fetch-debs.mjs \
    && DEBIAN_FRONTEND=noninteractive apt-get --no-download install -y --no-install-recommends bubblewrap=0.8.0-2+deb12u1 git=1:2.39.5-0+deb12u3 poppler-utils=22.12.0-2+deb12u3 ffmpeg=7:5.1.9-0+deb12u1 openssl=3.0.22-1~deb12u2 ca-certificates=20250419~deb12u2 python3=3.11.2-1+b1 python3-minimal=3.11.2-1+b1 tesseract-ocr=5.3.0-2 tesseract-ocr-eng=1:4.1.0-2 tesseract-ocr-chi-sim=1:4.1.0-2 libreoffice-core=4:7.4.7-1+deb12u14 libreoffice-writer=4:7.4.7-1+deb12u14 libreoffice-calc=4:7.4.7-1+deb12u14 libreoffice-impress=4:7.4.7-1+deb12u14 libpocketsphinx3=0.8+5prealpha+1-15 pocketsphinx-en-us=0.8+5prealpha+1-15 \
    && rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/*.deb /tmp/node-ca.pem /tmp/deb-uris /opt/dsh/.fetch-debs.mjs
COPY runtime/ /opt/dsh/runtime/
COPY deploy/converter-package-lock.json /opt/dsh/converter-package-lock.json
# Preserve existing configured entry/converter paths without duplicate source.
RUN mkdir -p /opt/dsh/tools \
    && ln -s runtime/plugins/kagent.mjs /opt/dsh/kagent-instructions.mjs \
    && ln -s ../runtime/converters/dsh-convert.py /opt/dsh/tools/dsh-convert.py
COPY bin/dsh-kagent /usr/local/bin/dsh-kagent
RUN groupadd --gid 65532 kagent \
    && useradd --uid 65532 --gid 65532 --home-dir /data/home --no-create-home kagent \
    && mkdir -p /data/home/.dsh /data/workspace /data/adapter /config /var/run/secrets/tokens \
    && chown -R 65532:65532 /data /config /var/run/secrets/tokens
ENV HOME=/data/home DSH_HOME=/data/home/.dsh DSH_TELEMETRY_DISABLED=1
USER 65532:65532
WORKDIR /data
EXPOSE 80 8081
ENTRYPOINT ["/usr/local/bin/dsh-kagent"]
