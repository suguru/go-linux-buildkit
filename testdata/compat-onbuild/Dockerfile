FROM scratch AS base
ONBUILD COPY --from=producer /artifacts/ /
FROM scratch AS producer
COPY --chmod=0640 message /artifacts/message
COPY --chown=123:456 message /artifacts/second
FROM base
ENV PATH=/usr/bin:/bin
CMD ["/message"]
