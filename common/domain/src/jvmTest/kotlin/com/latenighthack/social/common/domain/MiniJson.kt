package com.latenighthack.social.common.domain

/** Just enough JSON for the golden fixtures: objects, arrays, strings (no escapes beyond \" \\ \n), booleans, null. */
internal object MiniJson {
    fun write(value: Any?, indent: String = ""): String = when (value) {
        null -> "null"
        is Boolean -> value.toString()
        is Number -> value.toString()
        is String -> "\"" + value.replace("\\", "\\\\").replace("\"", "\\\"").replace("\n", "\\n") + "\""
        is List<*> -> if (value.isEmpty()) "[]" else
            value.joinToString(",\n", "[\n", "\n$indent]") { "$indent  " + write(it, "$indent  ") }
        is Map<*, *> -> if (value.isEmpty()) "{}" else
            value.entries.joinToString(",\n", "{\n", "\n$indent}") { "$indent  " + write(it.key as String) + ": " + write(it.value, "$indent  ") }
        else -> error("unsupported ${value::class}")
    }

    fun parse(text: String): Any? {
        val p = Parser(text)
        val v = p.value()
        p.ws()
        require(p.i == text.length) { "trailing JSON at ${p.i}" }
        return v
    }

    private class Parser(val s: String) {
        var i = 0
        fun ws() { while (i < s.length && s[i].isWhitespace()) i++ }
        fun value(): Any? {
            ws()
            return when (val c = s[i]) {
                '{' -> obj()
                '[' -> arr()
                '"' -> str()
                't' -> { i += 4; true }
                'f' -> { i += 5; false }
                'n' -> { i += 4; null }
                else -> { val st = i; while (i < s.length && (s[i].isDigit() || s[i] == '-')) i++; require(i > st) { "bad JSON char $c at $i" }; s.substring(st, i).toLong() }
            }
        }
        fun obj(): Map<String, Any?> {
            val m = LinkedHashMap<String, Any?>(); i++; ws()
            if (s[i] == '}') { i++; return m }
            while (true) {
                ws(); val k = str(); ws(); require(s[i++] == ':'); m[k] = value(); ws()
                if (s[i] == ',') { i++; continue }
                require(s[i++] == '}'); return m
            }
        }
        fun arr(): List<Any?> {
            val l = ArrayList<Any?>(); i++; ws()
            if (s[i] == ']') { i++; return l }
            while (true) {
                l += value(); ws()
                if (s[i] == ',') { i++; continue }
                require(s[i++] == ']'); return l
            }
        }
        fun str(): String {
            require(s[i++] == '"'); val sb = StringBuilder()
            while (s[i] != '"') {
                if (s[i] == '\\') { i++; sb.append(when (s[i]) { 'n' -> '\n'; else -> s[i] }) } else sb.append(s[i])
                i++
            }
            i++; return sb.toString()
        }
    }
}
