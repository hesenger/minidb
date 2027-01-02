# Arbiter

What lets two nodes decide who leads when one of them fails. It keeps some 200 bytes for each cluster: the epoch, who leads, the members and their addresses, and who is in sync. Never data of the databases.

It is a Cloudflare Worker with a Durable Object, and the free plan is enough: a cluster asks it some 6000 times a day when nothing happens.

## Put it to work

```sh
cd arbiter && npm install
openssl rand -hex 32                # the key; keep it in a file that only you can read
npx wrangler login
npx wrangler deploy                 # shows the address
npx wrangler secret put KEY         # asks for the key
```

Then give it to the cluster, once, in the folder of the node that leads:

```sh
./firecrest data --arbiter https://ADDRESS#KEY      # or --arbiter-file FILE, with that in the file
```

One arbiter can serve many clusters. Who has the key can change who leads in all of them.

## On this machine

```sh
echo 'KEY="a-key-of-tests-which-is-long-enough"' > .dev.vars
npm run dev
(cd standin && ARBITER_URL=http://127.0.0.1:8787 go test ./...)
(cd ../server_test && ARBITER_URL=http://127.0.0.1:8787 go test -run Worker ./...)
```

`standin/` is the same arbiter in Go and in memory, for the tests and the lab. One test asks both the same questions.
