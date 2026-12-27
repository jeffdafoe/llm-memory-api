# The two machines of .github/workflows/clean-install.yml.

# Google's public mirror of Docker Hub, as in ci.yml (LLM-1348). The tag is not
# pinned to a digest: the check is about Debian 13 as it is today.
FROM mirror.gcr.io/library/debian:13 AS debian
RUN echo 'Acquire::Retries "5";' > /etc/apt/apt.conf.d/80-retries

# A small Let's Encrypt: the test server of the ACME protocol.
FROM debian AS pebble
RUN apt-get update && apt-get install -y --no-install-recommends openssl pebble
RUN openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj /CN=pebble \
        -addext subjectAltName=DNS:pebble -keyout /etc/pebble.key -out /etc/pebble.crt
COPY pebble.json /etc/pebble.json
# Without these it waits and fails now and then on purpose, to test clients.
ENV PEBBLE_VA_NOSLEEP=1 PEBBLE_WFE_NONCEREJECT=0
CMD ["pebble", "-config", "/etc/pebble.json"]

# The new server. Docker's Debian image has no init system and leaves out
# packages that every Debian server has. Only what the install guide asks for
# (sudo, SSH) and what a server cannot be without goes in here. A package that
# the install needs and does not bring must stay missing: that is the fault
# this check looks for.
FROM debian AS server
RUN apt-get update \
    && apt-get install -y --no-install-recommends dbus openssh-server procps sudo systemd-sysv \
    && rm -rf /var/lib/apt/lists/*
# Docker's image has this file so that no service starts when a package is
# installed. A server does not have it.
RUN rm /usr/sbin/policy-rc.d
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
