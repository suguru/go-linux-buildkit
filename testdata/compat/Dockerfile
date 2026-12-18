FROM scratch AS files
COPY --chmod=0640 message /payload

FROM scratch
COPY --from=files /payload /message
ENV PATH=/usr/bin:/bin
LABEL fixture=compat
USER 123:456
EXPOSE 8080
CMD ["/message"]
