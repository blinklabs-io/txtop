# txtop

Mempool inspector for Cardano Node software.

# Usage

There's no configuration file. Everything is handled by environment variables.

This tool can connect to a cardano-node using either UNIX socket or TCP, such
as an exposed socat.

## Global variables

- `NETWORK` - Sets network and forces container defaults for `NETWORK` mode
    (use `dijkstra` for DijkstraNet, network magic 6)
- `REFRESH` - Sets how fast we refresh data (in seconds), defaults to 10
- `RETRIES` - Sets how many retries before aborting (currently unused)

- `REGISTRY_URL` - Gzipped tarball of the
    [CRFA offchain data registry](https://github.com/Cardano-Fans/crfa-offchain-data-registry)
    used to identify contracts, defaults to its `main` branch. It is fetched at
    startup and cached in the user cache directory, which is used if a later
    fetch fails. Matches outside the built-in address list show the project's
    icon, or 📜 when txtop has none for it. Set to `none` to disable.

## Cardano variables

- `CARDANO_NETWORK` - Sets network to connect to node unless NETWORK is set,
    defaults to mainnet
- `CARDANO_NODE_NETWORK_MAGIC` - (optional) Manually configure network magic
- `CARDANO_NODE_SOCKET_PATH` - Sets path to UNIX socket of node, defaults to
    /opt/cardano/ipc/socket unless NETWORK is set, then uses /ipc/node.socket
- `CARDANO_NODE_SOCKET_TCP_HOST` - Sets the TCP host for NtC communication
    (socat), defaults to empty
- `CARDANO_NODE_SOCKET_TCP_PORT` - Sets the TCP port for NtC communication
    (socat), defaults to 30001

# Development / Building

This requires Go 1.20 or better is installed. You also need `make`.

```bash
# Build
make
# Run
./txtop
```

You can also run the code without building a binary, first
```bash
go run .
```
