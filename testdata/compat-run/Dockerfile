FROM scratch AS tools
COPY --chmod=0755 busybox /bin/sh
COPY --chmod=0755 busybox /bin/ln
COPY --chmod=0755 busybox /bin/rm
WORKDIR /out
RUN echo hello > message && echo temporary > discard
RUN /bin/rm discard && /bin/ln message second && /bin/ln -s message current

FROM scratch
COPY --from=tools /out/ /
ENV PATH=/usr/bin:/bin
CMD ["/message"]
