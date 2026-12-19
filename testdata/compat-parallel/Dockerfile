FROM scratch AS common
COPY message /source

FROM common AS first
COPY --chmod=0640 message /first

FROM common AS second
COPY --chown=123:456 message /second

FROM scratch
COPY --from=first /first /first
COPY --from=second /second /second
ENV PATH=/usr/bin:/bin
CMD ["/first"]
