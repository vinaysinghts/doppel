#!/usr/bin/env bash
# Runs at every start of the container. Docker is set up with the old iptables,
# which needs kernel modules that newer hosts don't have. If Docker didn't come
# up, use the modern one (nft) and start it again.
up() { for _ in $(seq "$1"); do docker info >/dev/null 2>&1 && return; sleep 1; done; return 1; }

up 15 && exit 0
echo "Docker didn't start with the old iptables: trying the modern one"
sudo update-alternatives --set iptables /usr/sbin/iptables-nft
sudo update-alternatives --set ip6tables /usr/sbin/ip6tables-nft
sudo pkill dockerd
sleep 1
sudo sh -c 'nohup dockerd >/tmp/dockerd.log 2>&1 &'
up 45 && echo "Docker is running" && exit 0
echo "Docker still doesn't start. The end of its log:"
sudo tail -5 /tmp/dockerd.log
exit 1
