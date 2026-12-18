FROM scratch
COPY hello /hello
ENV GREETING="hello from go-linux"
RUN ["/hello", "build"]
RUN ["/hello"]
CMD ["/hello"]
