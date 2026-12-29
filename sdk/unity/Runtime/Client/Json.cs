#nullable enable
using System;
using System.Collections;
using System.Collections.Generic;
using System.Globalization;
using System.Text;

namespace FluxArena
{
    /// <summary>
    /// A small JSON reader and writer. It uses no reflection, so IL2CPP can strip nothing it needs. A field that is not there is
    /// a value whose Exists is false, and so is each field of that: <c>m["coin"]["x"].Number</c> never throws.
    /// </summary>
    public sealed class JsonValue
    {
        /// <summary>How deep a text may nest. Game servers run on machines nobody has to trust: a deep one must not end the game.</summary>
        private const int DeepestNesting = 64;

        private static readonly JsonValue Missing = new JsonValue(null);
        private static readonly JsonValue[] NoItems = new JsonValue[0];
        private static readonly Dictionary<string, JsonValue> NoFields = new Dictionary<string, JsonValue>();

        // null, bool, string, NumberText, List<JsonValue> or Dictionary<string, JsonValue>
        private readonly object? value;

        private JsonValue(object? value) => this.value = value;

        /// <summary>A number as it was written, so it is written back unchanged.</summary>
        private sealed class NumberText
        {
            public readonly string Text;
            public readonly double Value;

            public NumberText(string text, double value)
            {
                Text = text;
                Value = value;
            }
        }

        /// <summary>Whether there is a value here other than null.</summary>
        public bool Exists => value != null;

        /// <summary>The string, or null when this is no string.</summary>
        public string? Text => value as string;

        /// <summary>The number, or null when this is no number.</summary>
        public double? Number => (value as NumberText)?.Value;

        /// <summary>True only for the JSON value true.</summary>
        public bool IsTrue => value is bool b && b;

        /// <summary>The items of a list; empty when this is no list.</summary>
        public IReadOnlyList<JsonValue> Items => value as List<JsonValue> ?? (IReadOnlyList<JsonValue>)NoItems;

        /// <summary>The fields of an object; empty when this is no object.</summary>
        public IReadOnlyDictionary<string, JsonValue> Fields => value as Dictionary<string, JsonValue> ?? NoFields;

        /// <summary>A field of an object.</summary>
        public JsonValue this[string name] => Fields.TryGetValue(name, out var v) ? v : Missing;

        /// <summary>The value as JSON.</summary>
        public override string ToString() => Write(this);

        internal string Str(string name) => this[name].Text ?? "";

        internal long Long(string name) => (long)(this[name].Number ?? 0);

        internal int Int(string name) => (int)(this[name].Number ?? 0);

        /// <summary>Reads a JSON text. Throws FormatException when it is not one.</summary>
        public static JsonValue Parse(string text)
        {
            var at = 0;
            var v = Read(text, ref at, 0);
            Space(text, ref at);
            if (at != text.Length) throw Wrong(at);
            return v;
        }

        /// <summary>
        /// Writes a value as JSON: null, bool, string, a number, a JsonValue, a dictionary with string keys, or a list of these.
        /// Throws ArgumentException for anything else, your own classes too: put their fields in a dictionary.
        /// </summary>
        public static string Write(object? value)
        {
            var to = new StringBuilder();
            Write(to, value, 0);
            return to.ToString();
        }

        /// <summary>An object of these fields; one whose value is null is left out, as JavaScript leaves out undefined.</summary>
        internal static Dictionary<string, object?> Object(params (string name, object? value)[] fields)
        {
            var o = new Dictionary<string, object?>();
            foreach (var (name, v) in fields)
            {
                if (v != null) o[name] = v;
            }
            return o;
        }

        private static FormatException Wrong(int at) => new FormatException("not JSON at character " + at.ToString(CultureInfo.InvariantCulture));

        private static void Space(string s, ref int at)
        {
            while (at < s.Length && (s[at] == ' ' || s[at] == '\n' || s[at] == '\r' || s[at] == '\t')) at++;
        }

        private static char Next(string s, ref int at)
        {
            Space(s, ref at);
            return at < s.Length ? s[at] : throw Wrong(at);
        }

        private static JsonValue Read(string s, ref int at, int depth)
        {
            if (depth > DeepestNesting) throw new FormatException("the JSON nests too deeply");
            switch (Next(s, ref at))
            {
                case '{':
                    return ReadObject(s, ref at, depth);
                case '[':
                    return ReadList(s, ref at, depth);
                case '"':
                    return new JsonValue(ReadString(s, ref at));
                case 't':
                    Word(s, ref at, "true");
                    return new JsonValue(true);
                case 'f':
                    Word(s, ref at, "false");
                    return new JsonValue(false);
                case 'n':
                    Word(s, ref at, "null");
                    return Missing;
                default:
                    return ReadNumber(s, ref at);
            }
        }

        private static JsonValue ReadObject(string s, ref int at, int depth)
        {
            var o = new Dictionary<string, JsonValue>();
            at++;
            if (Next(s, ref at) == '}')
            {
                at++;
                return new JsonValue(o);
            }
            for (;;)
            {
                if (Next(s, ref at) != '"') throw Wrong(at);
                var name = ReadString(s, ref at);
                if (Next(s, ref at) != ':') throw Wrong(at);
                at++;
                o[name] = Read(s, ref at, depth + 1);
                var c = Next(s, ref at);
                if (c != ',' && c != '}') throw Wrong(at);
                at++;
                if (c == '}') return new JsonValue(o);
            }
        }

        private static JsonValue ReadList(string s, ref int at, int depth)
        {
            var list = new List<JsonValue>();
            at++;
            if (Next(s, ref at) == ']')
            {
                at++;
                return new JsonValue(list);
            }
            for (;;)
            {
                list.Add(Read(s, ref at, depth + 1));
                var c = Next(s, ref at);
                if (c != ',' && c != ']') throw Wrong(at);
                at++;
                if (c == ']') return new JsonValue(list);
            }
        }

        private static void Word(string s, ref int at, string word)
        {
            if (string.CompareOrdinal(s, at, word, 0, word.Length) != 0) throw Wrong(at);
            at += word.Length;
        }

        private static string ReadString(string s, ref int at)
        {
            var to = new StringBuilder();
            for (at++; at < s.Length; at++)
            {
                var c = s[at];
                if (c == '"')
                {
                    at++;
                    return to.ToString();
                }
                if (c < ' ') throw Wrong(at);
                if (c != '\\')
                {
                    to.Append(c);
                    continue;
                }
                if (++at >= s.Length) break;
                switch (s[at])
                {
                    case '"': to.Append('"'); break;
                    case '\\': to.Append('\\'); break;
                    case '/': to.Append('/'); break;
                    case 'b': to.Append('\b'); break;
                    case 'f': to.Append('\f'); break;
                    case 'n': to.Append('\n'); break;
                    case 'r': to.Append('\r'); break;
                    case 't': to.Append('\t'); break;
                    case 'u':
                        if (at + 4 >= s.Length || !ushort.TryParse(s.Substring(at + 1, 4), NumberStyles.AllowHexSpecifier, CultureInfo.InvariantCulture, out var code)) throw Wrong(at);
                        to.Append((char)code);
                        at += 4;
                        break;
                    default:
                        throw Wrong(at);
                }
            }
            throw Wrong(at);
        }

        private static JsonValue ReadNumber(string s, ref int at)
        {
            var start = at;
            if (at < s.Length && s[at] == '-') at++;
            var whole = Digits(s, ref at);
            if (whole == 0 || (whole > 1 && s[at - whole] == '0')) throw Wrong(start);
            if (at < s.Length && s[at] == '.')
            {
                at++;
                if (Digits(s, ref at) == 0) throw Wrong(at);
            }
            if (at < s.Length && (s[at] == 'e' || s[at] == 'E'))
            {
                at++;
                if (at < s.Length && (s[at] == '+' || s[at] == '-')) at++;
                if (Digits(s, ref at) == 0) throw Wrong(at);
            }
            var text = s.Substring(start, at - start);
            // Too large a number is infinite on one runtime and an error on another.
            if (!double.TryParse(text, NumberStyles.Float, CultureInfo.InvariantCulture, out var d) || double.IsInfinity(d)) throw Wrong(start);
            return new JsonValue(new NumberText(text, d));
        }

        private static int Digits(string s, ref int at)
        {
            var start = at;
            while (at < s.Length && s[at] >= '0' && s[at] <= '9') at++;
            return at - start;
        }

        private static void Write(StringBuilder to, object? value, int depth)
        {
            if (depth > DeepestNesting) throw new ArgumentException("the value nests too deeply for JSON");
            switch (value)
            {
                case null:
                    to.Append("null");
                    break;
                case JsonValue v:
                    Write(to, v.value, depth);
                    break;
                case NumberText n:
                    to.Append(n.Text);
                    break;
                case bool b:
                    to.Append(b ? "true" : "false");
                    break;
                case string s:
                    WriteString(to, s);
                    break;
                case double d:
                    WriteReal(to, d, d.ToString("R", CultureInfo.InvariantCulture));
                    break;
                case float f:
                    WriteReal(to, f, f.ToString("R", CultureInfo.InvariantCulture));
                    break;
                case int _:
                case long _:
                case uint _:
                case ulong _:
                case short _:
                case ushort _:
                case byte _:
                case sbyte _:
                case decimal _:
                    to.Append(((IFormattable)value).ToString(null, CultureInfo.InvariantCulture));
                    break;
                case IDictionary o:
                    WriteObject(to, o, depth);
                    break;
                case IEnumerable list:
                    var next = "[";
                    foreach (var item in list)
                    {
                        to.Append(next);
                        Write(to, item, depth + 1);
                        next = ",";
                    }
                    to.Append(next == "[" ? "[]" : "]");
                    break;
                default:
                    throw new ArgumentException("JSON cannot hold a " + value.GetType().Name + ": put its fields in a dictionary");
            }
        }

        private static void WriteObject(StringBuilder to, IDictionary o, int depth)
        {
            var next = "{";
            foreach (DictionaryEntry field in o)
            {
                to.Append(next);
                WriteString(to, field.Key as string ?? throw new ArgumentException("a JSON object's names are strings"));
                to.Append(':');
                Write(to, field.Value, depth + 1);
                next = ",";
            }
            to.Append(next == "{" ? "{}" : "}");
        }

        private static void WriteReal(StringBuilder to, double d, string text)
        {
            if (double.IsNaN(d) || double.IsInfinity(d)) throw new ArgumentException("JSON cannot hold " + text);
            to.Append(text);
        }

        private static void WriteString(StringBuilder to, string s)
        {
            to.Append('"');
            foreach (var c in s)
            {
                switch (c)
                {
                    case '"': to.Append("\\\""); break;
                    case '\\': to.Append("\\\\"); break;
                    case '\n': to.Append("\\n"); break;
                    case '\r': to.Append("\\r"); break;
                    case '\t': to.Append("\\t"); break;
                    default:
                        if (c < ' ') to.Append("\\u").Append(((int)c).ToString("x4", CultureInfo.InvariantCulture));
                        else to.Append(c);
                        break;
                }
            }
            to.Append('"');
        }
    }
}
