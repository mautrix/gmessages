(async () => {
	if (location.hostname !== "messages.google.com") {
		return new Promise(() => {})
	}
	if (globalThis.mautrixBotGuard) {
		return globalThis.mautrixBotGuard
	}
	const finish = (value) => ({ botguard_token: JSON.stringify(value) })
	const mint = async () => {
		let config
		if (location.pathname === "/web/config") {
			try {
				config = JSON.parse(document.body.innerText)
			} catch {}
		}
		if (!config) {
			config = await (await fetch("/web/config", { credentials: "include" })).json()
		}
		const email = config[4]?.[1]
		const requestKey = config[3]?.[0]?.find((flag) => flag[0] === "E7HgEf")?.[1]?.[2]
		if (!email || !requestKey) {
			return finish({ error: "missing email or request key in config" })
		}
		const createResp = await fetch("https://waa-pa.googleapis.com/$rpc/google.internal.waa.v1.Waa/Create", {
			method: "POST",
			headers: {
				"Content-Type": "application/json+protobuf",
				"X-Goog-Api-Key": "AIzaSyBGb5fGAyC-pRcRU6MUHb__b_vKha71HRE",
				"X-User-Agent": "grpc-web-javascript/0.1",
			},
			body: JSON.stringify([requestKey]),
		})
		const created = await createResp.json()
		let challenge = created[0]
		if (!challenge && created[1]) {
			const shifted = Uint8Array.from(atob(created[1]), (c) => (c.charCodeAt(0) + 97) & 0xff)
			challenge = JSON.parse(new TextDecoder().decode(shifted))
		}
		const scriptURL = challenge?.[2]?.[3]
		const program = challenge?.[4]
		const globalName = challenge?.[5]
		if (!scriptURL || !program || !globalName) {
			return finish({ error: `unexpected Waa/Create response (status ${createResp.status})` })
		}
		const src = new URL(scriptURL, "https://www.google.com").href
		const policy = globalThis.trustedTypes?.createPolicy("botguard-js-src", { createScriptURL: () => src })
		await new Promise((resolve, reject) => {
			const script = document.createElement("script")
			script.src = policy ? policy.createScriptURL(src) : src
			script.onload = resolve
			script.onerror = () => reject(new Error("failed to load BotGuard interpreter"))
			;(document.head || document.documentElement).appendChild(script)
		})
		const snapshot = await new Promise((resolve) => {
			globalThis[globalName].a(program, resolve, true, undefined, () => {}, [[], []], undefined, false, [() => {}, () => {}, () => {}, () => {}])
		})
		const salt = crypto.randomUUID().toUpperCase()
		const hash = async (value) => Array.from(
			new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(value + salt))),
			(b) => b.toString(16).padStart(2, "0"),
		).join("")
		const bindings = { selfId: await hash(email), salt: await hash("") }
		const token = await new Promise((resolve) => snapshot(resolve, [bindings]))
		if (typeof token !== "string" || !token) {
			return finish({ error: "BotGuard returned empty token" })
		}
		if (token === program) {
			return finish({ error: `BotGuard interpreter did not accept program (prefix ${program.slice(0, 3)}, length ${token.length})` })
		}
		const uaData = navigator.userAgentData
		return finish({
			token,
			salt,
			user_agent: navigator.userAgent,
			sec_ch_ua: uaData?.brands.map((b) => `"${b.brand}";v="${b.version}"`).join(", "),
			sec_ch_ua_mobile: uaData ? (uaData.mobile ? "?1" : "?0") : undefined,
			sec_ch_ua_platform: uaData?.platform ? `"${uaData.platform}"` : undefined,
		})
	}
	const timeout = new Promise((resolve) => setTimeout(() => resolve(finish({ error: "timed out" })), 25000))
	return (globalThis.mautrixBotGuard = Promise.race([mint().catch((err) => finish({ error: String(err) })), timeout]))
})()
