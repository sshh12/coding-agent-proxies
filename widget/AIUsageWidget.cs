// AI Usage Widget: a small desktop panel plus a tray icon that draws cap's status document.
//
// cap owns every fact shown here (accounts, percentages, severity, notes, routing). The widget
// polls GET /api/status, draws it, and posts two commands: /api/refresh and /api/routing. The
// document is described in internal/server/status_types.go.
//
// Built by build.ps1 with the C# compiler that ships with .NET Framework, so: C# 5 only.
//
//   AIUsageWidget.exe                          run (a second launch brings the first to the front)
//     --home <dir>                             cap's folder; default: the parent of ...\bin
//     --data <dir>                             settings, cache and log folder, for tests
//   AIUsageWidget.exe --install | --uninstall  Startup and Start menu shortcuts
//   AIUsageWidget.exe --exit                   ask the running widget to close, wait up to 5 s
//   AIUsageWidget.exe --disable                exit and suspend automatic startup until next launch
//   AIUsageWidget.exe --snapshot <png> [--file <status.json>] [--scale 1.5] [--offline]

using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Drawing;
using System.Drawing.Drawing2D;
using System.Drawing.Imaging;
using System.Drawing.Text;
using System.Globalization;
using System.IO;
using System.IO.MemoryMappedFiles;
using System.Net;
using System.Reflection;
using System.Runtime.InteropServices;
using System.Runtime.Versioning;
using System.Text;
using System.Text.RegularExpressions;
using System.Threading;
using System.Web.Script.Serialization;
using System.Windows.Forms;
using Timer = System.Windows.Forms.Timer;

[assembly: AssemblyTitle("AI Usage Widget")]
[assembly: AssemblyProduct("AI Usage Widget")]
[assembly: AssemblyVersion("1.0.0.0")]
// Without this the runtime assumes .NET 4.0 behaviour and WinForms ignores DPI changes.
[assembly: TargetFramework(".NETFramework,Version=v4.8", FrameworkDisplayName = ".NET Framework 4.8")]

namespace AIUsageWidget
{
    // ---- Entry point -----------------------------------------------------------------------------

    static class Program
    {
        [STAThread]
        static int Main(string[] args)
        {
            try
            {
                string error = App.ParseArgs(args);
                if (error != null) return Fail(error, 2);
                if (App.Mode == "exit" || App.Mode == "disable")
                {
                    if (!SingleInstance.AskToExit(5000)) return Fail("The widget is still running. Choose Exit from its tray icon, then try again.", 1);
                    if (App.Mode == "disable") Shortcuts.Disable();
                    return 0;
                }
                if (App.Mode == "install") { Shortcuts.Install(); return 0; }
                if (App.Mode == "uninstall") { Shortcuts.Uninstall(); return 0; }
                if (App.Mode == "snapshot") { Snapshot.Save(); return 0; }
                Shortcuts.Restore();
                return RunWidget();
            }
            catch (Exception e) { return Fail(e.GetType().Name + ": " + e.Message, 1); }
        }

        static int Fail(string message, int code)
        {
            Log.Write(message);
            Console.Error.WriteLine(message);   // seen only when the caller redirects output
            return code;
        }

        static int RunWidget()
        {
            using (SingleInstance instance = new SingleInstance())
            {
                if (!instance.IsFirst) { SingleInstance.ShowFirst(); return 0; }
                Application.EnableVisualStyles();
                Application.SetCompatibleTextRenderingDefault(false);
                Application.SetUnhandledExceptionMode(UnhandledExceptionMode.CatchException);
                Application.ThreadException += delegate(object s, ThreadExceptionEventArgs e) { Log.Write("unhandled: " + e.Exception); };
                AppDomain.CurrentDomain.UnhandledException += delegate(object s, UnhandledExceptionEventArgs e) { Log.Write("fatal: " + e.ExceptionObject); };
                using (WidgetForm form = new WidgetForm())
                {
                    instance.Listen(form.ShowFromOutside, form.ExitFromOutside);
                    Log.Write("started, cap home " + App.Home);
                    Application.Run(form);
                    Log.Write("exited");
                }
            }
            return 0;
        }
    }

    // Command line and folders.
    static class App
    {
        public static string Mode = "run";
        public static string Home;
        public static bool HomeGiven, DataGiven, Offline;
        public static string DataDir;
        public static string PngPath, DocPath;
        public static float Scale = 1f;

        public static string ExePath { get { return Assembly.GetExecutingAssembly().Location; } }
        public static string CapExe { get { return Path.Combine(Home, "bin", "cap.exe"); } }

        static App()
        {
            string exeDir = Path.GetDirectoryName(ExePath);
            Home = string.Equals(Path.GetFileName(exeDir), "bin", StringComparison.OrdinalIgnoreCase)
                ? Path.GetDirectoryName(exeDir) : exeDir;
            DataDir = Path.Combine(LocalAppData, "AIUsageWidget");
        }

        public static string LocalAppData
        {
            get { return Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData); }
        }

        // Returns what is wrong with the arguments, or null.
        public static string ParseArgs(string[] args)
        {
            for (int i = 0; i < args.Length; i++)
            {
                string a = args[i];
                if (a == "--install" || a == "--uninstall" || a == "--exit" || a == "--disable") { Mode = a.Substring(2); continue; }
                if (a == "--offline") { Offline = true; continue; }
                if (a != "--home" && a != "--data" && a != "--snapshot" && a != "--file" && a != "--scale") return "Unknown option: " + a;
                if (++i >= args.Length) return a + " needs a value.";
                string v = args[i];
                if (a == "--home") { Home = Path.GetFullPath(v); HomeGiven = true; }
                else if (a == "--data") { DataDir = Path.GetFullPath(v); DataGiven = true; }
                else if (a == "--snapshot") { Mode = "snapshot"; PngPath = Path.GetFullPath(v); }
                else if (a == "--file") DocPath = Path.GetFullPath(v);
                else if (!float.TryParse(v, NumberStyles.Float, CultureInfo.InvariantCulture, out Scale) || Scale < 0.5f || Scale > 5f) return "--scale must be between 0.5 and 5.";
            }
            return null;
        }

        // Writes through a temporary file, so a crash never leaves half a file behind.
        public static void WriteFile(string name, string text)
        {
            Directory.CreateDirectory(DataDir);
            string path = Path.Combine(DataDir, name), tmp = path + ".tmp";
            File.WriteAllText(tmp, text, new UTF8Encoding(false));
            if (File.Exists(path)) File.Replace(tmp, path, null); else File.Move(tmp, path);
        }

        public static string ReadFile(string name)
        {
            string path = Path.Combine(DataDir, name);
            return File.Exists(path) ? File.ReadAllText(path) : null;
        }
    }

    static class Log
    {
        const int MaxBytes = 200 * 1024;
        static readonly object gate = new object();
        public static string Secret = "";   // cap's token: blanked if an error message ever contains it

        public static void Write(string message)
        {
            lock (gate)
            {
                try
                {
                    if (Secret.Length > 0) message = message.Replace(Secret, "***");
                    Directory.CreateDirectory(App.DataDir);
                    string path = Path.Combine(App.DataDir, "widget.log");
                    FileInfo f = new FileInfo(path);
                    if (f.Exists && f.Length > MaxBytes - 4096)
                    {
                        string old = File.ReadAllText(path);   // keep the newer half
                        int cut = old.IndexOf('\n', old.Length / 2);
                        File.WriteAllText(path, old.Substring(cut + 1), new UTF8Encoding(false));
                    }
                    if (message.Length > 4000) message = message.Substring(0, 4000);
                    File.AppendAllText(path, DateTime.UtcNow.ToString("yyyy-MM-dd HH:mm:ss'Z'", CultureInfo.InvariantCulture) + "  " + message + Environment.NewLine, new UTF8Encoding(false));
                }
                catch (IOException) { }
                catch (UnauthorizedAccessException) { }
            }
        }
    }

    // One widget per user session. A test run with its own --data folder is its own instance, so it
    // never signals the real one.
    sealed class SingleInstance : IDisposable
    {
        static string Name
        {
            get
            {
                if (!App.DataGiven) return @"Local\AIUsageWidget";
                uint h = 2166136261;
                foreach (char c in App.DataDir.TrimEnd('\\').ToLowerInvariant()) h = unchecked((h ^ c) * 16777619);
                return @"Local\AIUsageWidget-" + h.ToString("x8");
            }
        }

        public readonly bool IsFirst;
        readonly Mutex mutex;
        readonly MemoryMappedFile pid;
        readonly EventWaitHandle show, exit;

        public SingleInstance()
        {
            mutex = new Mutex(false, Name);
            try { IsFirst = mutex.WaitOne(0); }
            catch (AbandonedMutexException) { IsFirst = true; }
            if (!IsFirst) return;
            show = new EventWaitHandle(false, EventResetMode.AutoReset, Name + ".show");
            exit = new EventWaitHandle(false, EventResetMode.AutoReset, Name + ".exit");
            pid = MemoryMappedFile.CreateOrOpen(Name + ".pid", 4);   // lets --exit wait for the process, not just the mutex
            using (MemoryMappedViewAccessor v = pid.CreateViewAccessor()) v.Write(0, Process.GetCurrentProcess().Id);
        }

        public void Listen(Action onShow, Action onExit)
        {
            ThreadPool.RegisterWaitForSingleObject(show, delegate { onShow(); }, null, -1, false);
            ThreadPool.RegisterWaitForSingleObject(exit, delegate { onExit(); }, null, -1, true);
        }

        public static void ShowFirst()
        {
            Native.AllowSetForegroundWindow(-1);   // the user started this process, so it may pass on the right to come forward
            Signal(".show");
        }

        // True when no widget is left running.
        public static bool AskToExit(int timeoutMs)
        {
            Mutex m;
            if (!Mutex.TryOpenExisting(Name, out m)) return true;
            m.Dispose();
            Process p = null;
            try
            {
                using (MemoryMappedFile f = MemoryMappedFile.OpenExisting(Name + ".pid"))
                using (MemoryMappedViewAccessor v = f.CreateViewAccessor()) p = Process.GetProcessById(v.ReadInt32(0));
            }
            catch (FileNotFoundException) { return true; }   // it closed in the meantime
            catch (ArgumentException) { return true; }
            using (p) { Signal(".exit"); return p.WaitForExit(timeoutMs); }
        }

        static void Signal(string which)
        {
            EventWaitHandle e;
            if (!EventWaitHandle.TryOpenExisting(Name + which, out e)) return;
            e.Set();
            e.Dispose();
        }

        public void Dispose()
        {
            if (IsFirst) { show.Dispose(); exit.Dispose(); pid.Dispose(); mutex.ReleaseMutex(); }
            mutex.Dispose();
        }
    }

    static class Native
    {
        [DllImport("user32.dll")] public static extern bool DestroyIcon(IntPtr handle);
        [DllImport("user32.dll")] public static extern bool AllowSetForegroundWindow(int processId);
        [DllImport("dwmapi.dll")] public static extern int DwmSetWindowAttribute(IntPtr hwnd, int attr, ref int value, int size);
    }

    // ---- The status document ---------------------------------------------------------------------

    // Reads loosely on purpose: a missing, null or oddly typed field becomes empty and unknown fields
    // are ignored, so cap can add to the document without breaking an older widget.
    static class Json
    {
        public static Dictionary<string, object> Parse(string text)
        {
            JavaScriptSerializer js = new JavaScriptSerializer();
            js.MaxJsonLength = 16 * 1024 * 1024;
            Dictionary<string, object> d = js.DeserializeObject(text) as Dictionary<string, object>;
            if (d == null) throw new FormatException("not a JSON object");
            return d;
        }

        static object Get(Dictionary<string, object> d, string key)
        {
            object v;
            return d != null && d.TryGetValue(key, out v) ? v : null;
        }

        public static string Str(Dictionary<string, object> d, string key)
        {
            string s = Get(d, key) as string;
            if (string.IsNullOrEmpty(s)) return "";
            if (s.Length > 500) s = s.Substring(0, 500);
            return Regex.Replace(s, @"\s+", " ").Trim();   // everything is drawn as running text
        }

        public static bool Bool(Dictionary<string, object> d, string key) { object v = Get(d, key); return v is bool && (bool)v; }

        public static double? Num(Dictionary<string, object> d, string key)
        {
            object v = Get(d, key);
            if (!(v is int || v is long || v is decimal || v is double)) return null;
            double n = Convert.ToDouble(v, CultureInfo.InvariantCulture);
            return double.IsNaN(n) || double.IsInfinity(n) ? (double?)null : n;
        }

        public static DateTime? Time(Dictionary<string, object> d, string key)
        {
            DateTimeOffset t;
            if (!DateTimeOffset.TryParse(Get(d, key) as string, CultureInfo.InvariantCulture, DateTimeStyles.AssumeUniversal, out t)) return null;
            return t.Year < 2000 ? (DateTime?)null : t.UtcDateTime;   // Go writes an unset time as year 1
        }

        public static List<Dictionary<string, object>> List(Dictionary<string, object> d, string key)
        {
            List<Dictionary<string, object>> list = new List<Dictionary<string, object>>();
            object[] items = Get(d, key) as object[];
            if (items == null) return list;
            foreach (object o in items) { Dictionary<string, object> e = o as Dictionary<string, object>; if (e != null) list.Add(e); }
            return list;
        }
    }

    sealed class Doc
    {
        public DateTime? Now;
        public readonly List<Route> Routes = new List<Route>();
        public readonly List<Account> Accounts = new List<Account>();

        public static Doc Parse(string text)
        {
            Dictionary<string, object> d = Json.Parse(text);
            Doc doc = new Doc();
            doc.Now = Json.Time(d, "now");
            foreach (Dictionary<string, object> r in Json.List(d, "routes")) doc.Routes.Add(new Route(r));
            foreach (Dictionary<string, object> a in Json.List(d, "accounts")) doc.Accounts.Add(new Account(a));
            return doc;
        }
    }

    sealed class Route
    {
        public readonly string Tool, Command, Source, SourceName, Model, Note;
        public readonly DateTime? LastUsed;

        public Route(Dictionary<string, object> d)
        {
            Tool = Json.Str(d, "tool"); Command = Json.Str(d, "command"); Source = Json.Str(d, "source");
            SourceName = Json.Str(d, "source_name"); Model = Json.Str(d, "model"); Note = Json.Str(d, "note");
            LastUsed = Json.Time(d, "last_used");
        }

        public bool Idle { get { return Source == "idle" || Source == ""; } }
        public bool Shown { get { return LastUsed != null || !Idle; } }
    }

    sealed class Account
    {
        public readonly string Id, Kind, Tool, Name, Short, Command, Plan, Status, Note, Severity;
        public readonly bool Current;
        public readonly DateTime? CheckedAt;
        public readonly double? Percent;
        public readonly List<Row> Rows = new List<Row>();

        public Account(Dictionary<string, object> d)
        {
            Id = Json.Str(d, "id"); Kind = Json.Str(d, "kind"); Tool = Json.Str(d, "tool"); Name = Json.Str(d, "name");
            Short = Json.Str(d, "short"); Command = Json.Str(d, "command"); Plan = Json.Str(d, "plan"); Status = Json.Str(d, "status");
            Note = Json.Str(d, "note"); Severity = Json.Str(d, "severity"); Current = Json.Bool(d, "current");
            CheckedAt = Json.Time(d, "checked_at"); Percent = Json.Num(d, "percent");
            foreach (Dictionary<string, object> r in Json.List(d, "rows")) Rows.Add(new Row(r));
        }

        // Old or unconfirmed numbers are drawn grey. "blocked" is current, so it keeps its colours.
        public bool Grey { get { return Status == "stale" || Status == "signin" || Status == "error"; } }
    }

    sealed class Row
    {
        public readonly string Type, Label, Value, Severity, Detail;
        public readonly double? Percent;
        public readonly DateTime? ResetsAt;
        public readonly List<Segment> Segments = new List<Segment>();

        public Row(Dictionary<string, object> d)
        {
            Type = Json.Str(d, "type"); Label = Json.Str(d, "label"); Value = Json.Str(d, "value"); Severity = Json.Str(d, "severity");
            Detail = Json.Str(d, "detail"); Percent = Json.Num(d, "percent"); ResetsAt = Json.Time(d, "resets_at");
            foreach (Dictionary<string, object> s in Json.List(d, "segments")) Segments.Add(new Segment(s));
        }
    }

    sealed class Segment
    {
        public readonly string Name, Value;
        public readonly double Share;
        public Segment(Dictionary<string, object> d) { Name = Json.Str(d, "name"); Value = Json.Str(d, "value"); Share = Json.Num(d, "share") ?? 0; }
    }

    // ---- Wording ---------------------------------------------------------------------------------

    static class Words
    {
        public const string Dot = " \u00B7 ";

        public static string Age(DateTime? utc, DateTime now)
        {
            if (utc == null) return "";
            int m = (int)Math.Floor((now - utc.Value).TotalMinutes);
            if (m < 1) return "just now";
            if (m < 60) return m + "m ago";
            return m < 1440 ? m / 60 + "h ago" : m / 1440 + "d ago";
        }

        public static string Reset(DateTime? utc, DateTime now)
        {
            if (utc == null) return "";
            TimeSpan span = utc.Value - now;
            if (span.TotalSeconds <= 0) return "reset since";
            if (span.TotalHours < 24)
                return span.Hours > 0 ? "resets in " + span.Hours + "h " + span.Minutes + "m" : "resets in " + Math.Max(1, span.Minutes) + "m";
            return "resets " + utc.Value.ToLocalTime().ToString(span.TotalDays > 7 ? "MMM d" : "ddd h:mm tt", CultureInfo.InvariantCulture);
        }

        public static string Percent(double p)
        {
            return p.ToString(p > 0 && p < 10 && p != Math.Floor(p) ? "0.#" : "0", CultureInfo.InvariantCulture) + "%";
        }

        public static string Join(string a, string b) { return a == "" ? b : b == "" ? a : a + Dot + b; }

        // "Alt 98% | Claude 100%". Windows allows 63 characters, so accounts that don't fit are dropped.
        public static string Tooltip(Doc doc, string prefix)
        {
            string tip = "";
            foreach (Account a in doc == null ? new List<Account>() : doc.Accounts)
            {
                string part = (a.Short == "" ? a.Name : a.Short) + " " + (a.Percent == null ? "?" : Percent(a.Percent.Value));
                string next = tip == "" ? part : tip + " | " + part;
                if (prefix.Length + 1 + next.Length > 63) break;
                tip = next;
            }
            return prefix == "" ? (tip == "" ? "AI usage" : tip) : tip == "" ? prefix : prefix + "\n" + tip;
        }
    }

    // ---- Drawing ---------------------------------------------------------------------------------

    // Everything one frame depends on.
    sealed class Frame
    {
        public Doc Doc;
        public DateTime Now = DateTime.UtcNow;
        public string Banner = "";      // above everything: why nothing updates, or a command that failed
        public bool BannerCalm;         // drawn grey instead of amber
        public bool Dimmed;             // the document is not live
        public string Empty = "";       // shown when there is nothing to draw
    }

    sealed class Painter : IDisposable
    {
        public static readonly Color Bg = Hex("#1C1C1F"), Border = Hex("#38383F"), TextColor = Hex("#ECECEE"), DimColor = Hex("#9C9CA3"),
            TrackColor = Hex("#34343B"), StaleColor = Hex("#5F5F66"), ChipColor = Hex("#2C2C33"),
            Normal = Hex("#5B9BF0"), Warning = Hex("#F2A93B"), Critical = Hex("#E5534B");
        static readonly Color[] OtherSegments = { Hex("#B07CE8"), Hex("#E0C341"), Hex("#7FB3D5") };

        const int WidthAt100 = 360;
        readonly float S;
        public readonly int Width;
        readonly Font title, body, bold, small, mono;
        readonly SolidBrush text = new SolidBrush(TextColor), dim = new SolidBrush(DimColor), track = new SolidBrush(TrackColor),
            chip = new SolidBrush(ChipColor), amber = new SolidBrush(Warning), red = new SolidBrush(Critical), accent = new SolidBrush(Normal);
        readonly Pen divider;
        readonly StringFormat left, right, wrap;
        readonly Bitmap measureBitmap = new Bitmap(1, 1);
        readonly Graphics measure;

        // Set for the duration of one pass over the frame.
        Graphics g;
        bool draw;
        DateTime now;

        public Painter(float scale)
        {
            S = scale;
            Width = (int)(WidthAt100 * scale);
            title = MakeFont("Segoe UI", 9.5f, FontStyle.Bold);
            body = MakeFont("Segoe UI", 8.5f, FontStyle.Regular);
            bold = MakeFont("Segoe UI", 8.5f, FontStyle.Bold);
            small = MakeFont("Segoe UI", 7.5f, FontStyle.Regular);
            mono = MakeFont("Consolas", 7.5f, FontStyle.Regular);
            divider = new Pen(Border, S);
            left = new StringFormat(StringFormatFlags.NoWrap);
            right = new StringFormat(StringFormatFlags.NoWrap); right.Alignment = StringAlignment.Far;
            wrap = new StringFormat(StringFormatFlags.LineLimit); wrap.Trimming = StringTrimming.EllipsisWord;
            measure = Graphics.FromImage(measureBitmap);
        }

        static Color Hex(string s) { return ColorTranslator.FromHtml(s); }

        // Sized in pixels from the window's own DPI, so it doesn't depend on the target's resolution.
        Font MakeFont(string family, float points, FontStyle style) { return new Font(family, points * 96f / 72f * S, style, GraphicsUnit.Pixel); }

        public static Color SeverityColor(string severity)
        {
            return severity == "critical" ? Critical : severity == "warning" ? Warning : Normal;
        }

        public int Measure(Frame f) { return Pass(measure, false, f); }
        public void Paint(Graphics target, Frame f) { Pass(target, true, f); }

        // Lays the frame out, drawing it when asked. Returns the height in pixels.
        int Pass(Graphics target, bool drawing, Frame f)
        {
            g = target; draw = drawing; now = f.Now;
            g.SmoothingMode = SmoothingMode.AntiAlias;
            g.TextRenderingHint = TextRenderingHint.ClearTypeGridFit;
            float pad = 12 * S, x = pad, w = Width - 2 * pad, y = pad;

            if (f.Banner != "") y += Wrapped(f.Banner, f.BannerCalm ? dim : amber, x, y - 2 * S, w, 3) + 4 * S;
            float contentTop = y - 2 * S;

            bool any = false;
            if (f.Doc != null)
            {
                foreach (Route r in f.Doc.Routes)
                {
                    if (!r.Shown) continue;
                    if (any) y += 3 * S;
                    y = DrawRoute(r, x, y, w);
                    any = true;
                }
                foreach (Account a in f.Doc.Accounts)
                {
                    if (any)
                    {
                        y += 3 * S;
                        if (draw) g.DrawLine(divider, x, y, x + w, y);
                        y += 9 * S;
                    }
                    y = DrawCard(a, x, y, w);
                    any = true;
                }
            }
            if (!any && f.Empty != "") y += Wrapped(f.Empty, dim, x, y, w, 3);
            if (draw && f.Dimmed && any)
                using (SolidBrush veil = new SolidBrush(Color.FromArgb(130, Bg))) g.FillRectangle(veil, 0, contentTop, Width, y - contentTop + pad);
            return (int)Math.Ceiling(y + 5 * S);
        }

        // "claude-auto > Side project         claude-fable-5-2", then the note.
        float DrawRoute(Route r, float x, float y, float w)
        {
            float end = x + w, cx = x + DrawChip(r.Command, x, y, w * 0.45f);
            if (r.Command != "")
            {
                float ty = y + 7.5f * S;
                if (draw) g.FillPolygon(dim, new PointF[] { new PointF(cx + 5 * S, ty - 3.5f * S), new PointF(cx + 9 * S, ty), new PointF(cx + 5 * S, ty + 3.5f * S) });
                cx += 11 * S;
            }
            bool refused = r.Source == "none";
            string source = r.Idle ? "idle" : r.SourceName != "" ? r.SourceName : refused ? "refused" : r.Source;
            Font font = r.Idle ? body : bold;
            float sw = Math.Min(TextWidth(source, font), end - cx);
            Left(source, font, r.Idle ? dim : refused ? red : text, cx, y - 0.5f * S, sw);
            string side = r.Idle ? (r.LastUsed == null ? "" : "last used " + Words.Age(r.LastUsed, now)) : r.Model;
            Right(side, small, dim, cx + sw + 4 * S, y + S, end);
            y += 18 * S;
            if (r.Note != "") y += Wrapped(r.Note, dim, x, y, w, 2);
            return y;
        }

        float DrawCard(Account a, float x, float y, float w)
        {
            float end = x + w;
            string age = Words.Age(a.CheckedAt, now);
            if (a.Grey && age.EndsWith(" ago")) age = age.Substring(0, age.Length - 4) + " old";
            string side = Words.Join(a.Plan, age);

            // The name gives way first, then the chip, then the plan and age.
            float sideW = TextWidth(side, small), chipW = ChipWidth(a.Command), nameW = TextWidth(a.Name, title);
            float gap = 2 * S, over = nameW + gap + chipW + 6 * S + sideW - w;
            if (over > 0) { float cut = Math.Min(over, Math.Max(0, nameW - 110 * S)); nameW -= cut; over -= cut; }
            if (over > 0) chipW -= Math.Min(over, Math.Max(0, chipW - 60 * S));

            if (a.Current && draw) Pill(accent, x - 7 * S, y + 3 * S, 3 * S, 13 * S, true);   // new auto sessions start here
            Left(a.Name, title, text, x, y, nameW);
            float cx = x + nameW + gap;
            cx += DrawChip(a.Command, cx, y + 2.5f * S, chipW);
            Right(side, small, dim, cx + 4 * S, y + 2 * S, end);
            y += 21 * S;

            foreach (Row r in a.Rows) y = r.Type == "text" ? DrawTextRow(r, a.Grey, x, y, w) : DrawBarRow(r, a.Grey, x, y, w);
            if (a.Note != "") y += Wrapped(a.Note, amber, x, y, w, 3) + 2 * S;
            else if (a.Rows.Count == 0) y += Wrapped("No usage reported yet.", dim, x, y, w, 1) + 2 * S;
            return y;
        }

        float DrawTextRow(Row r, bool grey, float x, float y, float w)
        {
            float vw = Math.Min(TextWidth(r.Value, small), w * 0.6f);
            Left(r.Label, body, grey ? dim : text, x, y, w - vw - 4 * S);
            Right(r.Value, small, dim, x + w - vw, y + 1.5f * S, x + w);
            return y + 20 * S;
        }

        float DrawBarRow(Row r, bool grey, float x, float y, float w)
        {
            // A window that has passed its reset since cap last looked starts again at zero.
            bool known = r.Percent != null, rolled = known && r.ResetsAt != null && r.ResetsAt.Value <= now;
            double p = known && !rolled ? Math.Max(0, Math.Min(100, r.Percent.Value)) : 0;
            string severity = rolled ? "normal" : r.Severity, value = rolled ? "0%" : r.Value;

            Font vf = known ? bold : small;
            Brush vb = !known || grey ? dim : severity == "critical" ? red : severity == "warning" ? amber : text;
            float vw = Math.Min(TextWidth(value, vf), w * 0.6f);
            Right(value, vf, vb, x + w - vw, y + (known ? 0 : 1.5f * S), x + w);

            // The countdown keeps clear of a 46-pixel value column, so countdowns line up between rows.
            string reset = Words.Reset(r.ResetsAt, now);
            float re = x + w - Math.Max(50 * S, vw + 4 * S), rw = Math.Min(TextWidth(reset, small), Math.Max(0, re - x - 60 * S));
            Right(reset, small, dim, re - rw, y + 1.5f * S, re);
            Left(r.Label, body, grey ? dim : text, x, y, (reset == "" ? x + w - vw : re - rw) - 4 * S - x);

            float by = y + 18 * S, bh = 5 * S;
            if (draw)
            {
                Pill(track, x, by, w, bh, false);
                if (r.Segments.Count > 0 && !rolled) DrawStack(r, grey, x, by, w, bh);
                else if (p > 0)
                    using (SolidBrush fill = new SolidBrush(grey ? StaleColor : SeverityColor(severity)))
                        Pill(fill, x, by, Math.Max((float)(p / 100 * w), bh), bh, false);
            }
            y += 29 * S;
            if (r.Detail == "" && r.Segments.Count == 0) return y;
            y -= 4 * S;
            if (r.Detail != "") { Left(r.Detail, small, dim, x, y, w); y += 15 * S; }
            if (r.Segments.Count > 0) y = DrawLegend(r, grey, x, y + S, w);
            return y + 4 * S;
        }

        // Each segment's share of the whole track, clipped to its rounded ends.
        void DrawStack(Row r, bool grey, float x, float y, float w, float h)
        {
            using (GraphicsPath clip = PillPath(x, y, w, h, false))
            {
                g.SetClip(clip, CombineMode.Intersect);
                float cx = x;
                for (int i = 0; i < r.Segments.Count; i++)
                {
                    float sw = Math.Min((float)(Math.Max(0, r.Segments[i].Share) / 100 * w), x + w - cx);
                    if (sw <= 0) continue;
                    using (SolidBrush b = new SolidBrush(grey ? StaleColor : SegmentColor(r, i))) g.FillRectangle(b, cx, y, sw, h);
                    cx += sw;
                }
                g.ResetClip();
            }
        }

        float DrawLegend(Row r, bool grey, float x, float y, float w)
        {
            float cx = x + 2 * S, sq = 7 * S;
            for (int i = 0; i < r.Segments.Count; i++)
            {
                string label = (r.Segments[i].Name + " " + r.Segments[i].Value).Trim();
                float lw = Math.Min(TextWidth(label, small), w - sq - 6 * S);
                if (cx > x + 2 * S && cx + sq + 3 * S + lw > x + w) { cx = x + 2 * S; y += 15 * S; }
                if (draw)
                    using (SolidBrush b = new SolidBrush(grey ? StaleColor : SegmentColor(r, i))) g.FillRectangle(b, cx, y + 4 * S, sq, sq);
                Left(label, small, dim, cx + sq + 3 * S, y, lw);
                cx += sq + 3 * S + lw + 7 * S;
            }
            return y + 15 * S;
        }

        static Color SegmentColor(Row r, int index)
        {
            string name = r.Segments[index].Name.ToLowerInvariant();
            if (name.StartsWith("claude")) return Hex("#D97757");
            if (name.StartsWith("codex")) return Hex("#10A37F");
            return OtherSegments[index % OtherSegments.Length];
        }

        // ---- primitives

        float TextWidth(string s, Font f)
        {
            return s == "" ? 0 : (float)Math.Ceiling(g.MeasureString(s, f, 100000, left).Width) + 1;
        }

        // Cuts text to a width. GDI+ can do this itself, but then spreads the letters that are left.
        string Fit(string s, Font f, float width)
        {
            if (TextWidth(s, f) <= width + 1) return s;
            int fits = 0, tooLong = s.Length;
            while (tooLong - fits > 1)
            {
                int mid = (fits + tooLong) / 2;
                if (TextWidth(s.Substring(0, mid).TrimEnd() + "\u2026", f) <= width + 1) fits = mid; else tooLong = mid;
            }
            return s.Substring(0, fits).TrimEnd() + "\u2026";
        }

        void Left(string s, Font f, Brush b, float x, float y, float width)
        {
            if (draw && s != "" && width > 1) g.DrawString(Fit(s, f, width), f, b, x, y, left);
        }

        void Right(string s, Font f, Brush b, float x, float y, float end)
        {
            if (draw && s != "" && end - x > 1) g.DrawString(Fit(s, f, end - x), f, b, end, y, right);
        }

        // Small text over as many lines as it needs, up to maxLines. Returns the height used.
        float Wrapped(string s, Brush b, float x, float y, float w, int maxLines)
        {
            SizeF size = g.MeasureString(s, small, new SizeF(w, small.GetHeight(g) * maxLines + 2 * S), wrap);
            float h = (float)Math.Ceiling(size.Height);
            if (draw) g.DrawString(s, small, b, new RectangleF(x, y, w, h + 1), wrap);
            return Math.Max(14 * S, h);
        }

        float ChipWidth(string s) { return s == "" ? 0 : TextWidth(s, mono) + 6 * S; }

        // Returns the width used.
        float DrawChip(string s, float x, float y, float maxWidth)
        {
            if (s == "") return 0;
            float w = Math.Min(ChipWidth(s), maxWidth);
            if (draw) Pill(chip, x, y, w, 15 * S, false);
            Left(s, mono, dim, x + 3 * S, y + S, w - 5 * S);
            return w;
        }

        void Pill(Brush b, float x, float y, float w, float h, bool upright)
        {
            using (GraphicsPath path = PillPath(x, y, w, h, upright)) g.FillPath(b, path);
        }

        static GraphicsPath PillPath(float x, float y, float w, float h, bool upright)
        {
            GraphicsPath path = new GraphicsPath();
            if (upright) { path.AddArc(x, y, w, w, 180, 180); path.AddArc(x, y + h - w, w, w, 0, 180); }
            else { path.AddArc(x, y, h, h, 90, 180); path.AddArc(x + w - h, y, h, h, 270, 180); }
            path.CloseFigure();
            return path;
        }

        // Tray icon: arc length is the usage, colour the severity.
        public static Bitmap Ring(int size, double percent, Color color)
        {
            Bitmap bmp = new Bitmap(size, size);
            float t = Math.Max(2f, size * 0.2f), o = t / 2 + 0.5f, d = size - 2 * o;
            using (Graphics g = Graphics.FromImage(bmp))
            using (Pen back = new Pen(Color.FromArgb(120, 150, 150, 158), t))
            using (Pen arc = new Pen(color, t))
            {
                g.SmoothingMode = SmoothingMode.AntiAlias;
                g.DrawEllipse(back, o, o, d, d);
                float sweep = (float)(360 * Math.Max(0, Math.Min(100, percent)) / 100);
                if (sweep >= 359.5f) g.DrawEllipse(arc, o, o, d, d);
                else if (sweep > 0) g.DrawArc(arc, o, o, d, d, -90, sweep);
            }
            return bmp;
        }

        public void Dispose()
        {
            foreach (IDisposable d in new IDisposable[] { title, body, bold, small, mono, text, dim, track, chip, amber, red, accent, divider, left, right, wrap, measure, measureBitmap })
                d.Dispose();
        }
    }

    // ---- Talking to cap --------------------------------------------------------------------------

    enum Link { Unknown, Ok, Down, Slow, Denied, Failed }

    sealed class Reply
    {
        public Link Link;
        public int Http;
        public string Text, Error = "";
        public Doc Doc;
    }

    // Blocking calls: always used from a worker thread, one at a time.
    sealed class CapClient
    {
        const int TimeoutMs = 5000;
        string url = "", token = "";

        // cap writes this file at start and may change it at any time. True when it differs from before.
        bool ReadConfig()
        {
            string path = Path.Combine(App.Home, "data", "widget.json");
            try
            {
                if (!File.Exists(path)) return false;
                Dictionary<string, object> d = Json.Parse(File.ReadAllText(path));
                string u = Json.Str(d, "url").TrimEnd('/'), t = Json.Str(d, "token");
                if (u == "" || (u == url && t == token)) return false;
                url = u; token = t; Log.Secret = t;
                return true;
            }
            catch (Exception e) { Log.Write("widget.json unreadable: " + e.GetType().Name); return false; }
        }

        // A cap that moved or changed its token is found again within the same call.
        public Reply Send(string method, string path, string body)
        {
            if (url == "") ReadConfig();
            Reply r = SendOnce(method, path, body, true);
            bool lost = r.Link == Link.Down || r.Link == Link.Slow || r.Link == Link.Denied;
            if (lost && ReadConfig() && r.Link != Link.Slow) r = SendOnce(method, path, body, true);
            return r;
        }

        public bool Healthy()
        {
            ReadConfig();
            return SendOnce("GET", "/healthz", null, false).Http != 0;
        }

        Reply SendOnce(string method, string path, string body, bool wantDoc)
        {
            Reply r = new Reply();
            if (url == "") { r.Link = Link.Down; r.Error = "no data\\widget.json"; return r; }
            System.Threading.Timer deadline = null;
            try
            {
                HttpWebRequest q = (HttpWebRequest)WebRequest.Create(url + path);
                q.Proxy = null;                 // never through a system proxy
                q.Method = method; q.UserAgent = "AIUsageWidget"; q.KeepAlive = false; q.AllowAutoRedirect = false;
                q.Timeout = TimeoutMs; q.ReadWriteTimeout = TimeoutMs;
                q.ServicePoint.Expect100Continue = false;
                if (wantDoc) q.Headers["Authorization"] = "Bearer " + token;
                deadline = new System.Threading.Timer(delegate { q.Abort(); }, null, TimeoutMs, Timeout.Infinite);   // for the whole exchange
                if (method == "POST")
                {
                    byte[] bytes = Encoding.UTF8.GetBytes(body ?? "");
                    q.ContentLength = bytes.Length;
                    if (bytes.Length > 0)
                    {
                        q.ContentType = "application/json";
                        using (Stream s = q.GetRequestStream()) s.Write(bytes, 0, bytes.Length);
                    }
                }
                using (HttpWebResponse a = (HttpWebResponse)q.GetResponse())
                using (StreamReader reader = new StreamReader(a.GetResponseStream(), Encoding.UTF8))
                {
                    r.Http = (int)a.StatusCode;
                    r.Text = reader.ReadToEnd();
                }
                r.Link = Link.Ok;
                if (wantDoc) r.Doc = Doc.Parse(r.Text);
            }
            catch (WebException e)
            {
                r.Error = e.Status + ": " + e.Message;
                HttpWebResponse a = e.Response as HttpWebResponse;
                if (a != null) { r.Http = (int)a.StatusCode; a.Close(); r.Link = r.Http == 401 ? Link.Denied : Link.Failed; }
                else r.Link = e.Status == WebExceptionStatus.Timeout || e.Status == WebExceptionStatus.RequestCanceled ? Link.Slow : Link.Down;
            }
            catch (Exception e) { r.Error = e.GetType().Name + ": " + e.Message; r.Link = Link.Failed; }   // unreadable document or address
            finally { if (deadline != null) deadline.Dispose(); }
            return r;
        }

        // Runs cap.exe without a window and waits for it. Returns "" or what went wrong.
        public static string RunCap(string command)
        {
            try
            {
                ProcessStartInfo i = new ProcessStartInfo(App.CapExe, command);
                i.UseShellExecute = false; i.CreateNoWindow = true;
                i.WorkingDirectory = App.Home;
                i.EnvironmentVariables["CAP_HOME"] = App.Home;
                using (Process p = Process.Start(i))
                {
                    if (!p.WaitForExit(60000)) return "still running after 60 s";   // a restart lets running requests finish
                    return p.ExitCode == 0 ? "" : "exit code " + p.ExitCode;
                }
            }
            catch (Exception e) { return e.Message; }
        }
    }

    // ---- Settings, cache, shortcuts --------------------------------------------------------------

    sealed class Settings
    {
        public int? X, Y;
        public bool TopMost = true;

        public static Settings Load()
        {
            Settings s = new Settings();
            try
            {
                string own = App.ReadFile("settings.json");
                if (own != null) s.Read(own);
            }
            catch (Exception e) { Log.Write("settings: " + e.Message); }
            return s;
        }

        void Read(string json)
        {
            Dictionary<string, object> d = Json.Parse(json);
            double? x = Json.Num(d, "X"), y = Json.Num(d, "Y");
            if (x != null && y != null) { X = (int)x.Value; Y = (int)y.Value; }
            if (d.ContainsKey("TopMost")) TopMost = Json.Bool(d, "TopMost");
        }

        public void Save()
        {
            Dictionary<string, object> d = new Dictionary<string, object>();
            d["X"] = X; d["Y"] = Y; d["TopMost"] = TopMost;
            try { App.WriteFile("settings.json", new JavaScriptSerializer().Serialize(d)); }
            catch (Exception e) { Log.Write("settings: " + e.Message); }
        }
    }

    // The last document exactly as cap sent it, for the first paint after login.
    static class Cache
    {
        static readonly object gate = new object();
        static string last = "", lastSeen = "";
        static DateTime written = DateTime.MinValue;

        public static Doc Load()
        {
            try { string t = App.ReadFile("cache.json"); return t == null ? null : Doc.Parse(t); }
            catch (Exception e) { Log.Write("cache unreadable: " + e.Message); return null; }
        }

        // The document without its clock, to tell whether anything in it changed.
        public static string WithoutClock(string text) { return Regex.Replace(text, "\"now\"\\s*:\\s*\"[^\"]*\"", ""); }

        // Written when the content changed or the file is 5 minutes old, at most every 15 s; always when closing.
        public static void Save(string text, bool closing)
        {
            lock (gate)
            {
                if (text != null) last = text;
                if (last == "") return;
                double age = (DateTime.UtcNow - written).TotalSeconds;
                string seen = WithoutClock(last);
                if (!closing && (age < 15 || (age < 300 && seen == lastSeen))) return;
                try { App.WriteFile("cache.json", last); written = DateTime.UtcNow; lastSeen = seen; }
                catch (Exception e) { Log.Write("cache: " + e.Message); written = DateTime.UtcNow; }
            }
        }
    }

    static class Shortcuts
    {
        const string LinkName = "AI Usage Widget.lnk";
        static string startupDir = Environment.GetFolderPath(Environment.SpecialFolder.Startup);
        static string programsDir = Environment.GetFolderPath(Environment.SpecialFolder.Programs);

        static string StartupLink { get { return Path.Combine(startupDir, LinkName); } }

        public static bool StartsWithWindows
        {
            get { return File.Exists(StartupLink); }
            set { if (value) Create(StartupLink); else File.Delete(StartupLink); }
        }

        // Leave the Start menu shortcut intact. Reopening the widget there or from
        // the dashboard restores the user's previous "Start with Windows" choice.
        public static void Disable()
        {
            bool startup = !App.DataGiven && StartsWithWindows;
            if (App.ReadFile("disabled") == null) App.WriteFile("disabled", startup ? "startup" : "manual");
            if (startup) StartsWithWindows = false;
        }

        public static void Restore()
        {
            string previous = App.ReadFile("disabled");
            if (previous == null) return;
            if (!App.DataGiven && previous == "startup") StartsWithWindows = true;
            File.Delete(Path.Combine(App.DataDir, "disabled"));
        }

        public static void Install()
        {
            foreach (string dir in new string[] { startupDir, programsDir }) Create(Path.Combine(dir, LinkName));
        }

        public static void Uninstall()
        {
            foreach (string dir in new string[] { startupDir, programsDir }) File.Delete(Path.Combine(dir, LinkName));
        }

        static void Create(string path)
        {
            Type t = Type.GetTypeFromProgID("WScript.Shell");
            object shell = Activator.CreateInstance(t), link = null;
            try
            {
                link = t.InvokeMember("CreateShortcut", BindingFlags.InvokeMethod, null, shell, new object[] { path });
                Set(link, "TargetPath", App.ExePath);
                if (App.HomeGiven) Set(link, "Arguments", "--home \"" + App.Home.TrimEnd('\\') + "\"");
                Set(link, "WorkingDirectory", Path.GetDirectoryName(App.ExePath));
                Set(link, "IconLocation", App.ExePath + ",0");
                Set(link, "Description", "Claude and Codex usage at a glance");
                link.GetType().InvokeMember("Save", BindingFlags.InvokeMethod, null, link, null);
            }
            finally
            {
                if (link != null) Marshal.ReleaseComObject(link);
                Marshal.ReleaseComObject(shell);
            }
        }

        static void Set(object link, string name, string value)
        {
            link.GetType().InvokeMember(name, BindingFlags.SetProperty, null, link, new object[] { value });
        }
    }

    // --snapshot: one frame to a PNG, without a window.
    static class Snapshot
    {
        public static void Save()
        {
            Frame f = new Frame();
            Reply r = new Reply();
            if (App.DocPath != null)
            {
                f.Doc = Doc.Parse(File.ReadAllText(App.DocPath));
                f.Now = f.Doc.Now ?? f.Now;   // the document's own clock, so the picture is repeatable
                r.Link = Link.Ok;
            }
            else if (!App.Offline)
            {
                r = new CapClient().Send("GET", "/api/status", null);
                f.Doc = r.Doc;
            }
            if (App.Offline) r.Link = Link.Down;
            if (f.Doc == null) f.Doc = Cache.Load();
            DateTime? last = f.Doc == null ? null : f.Doc.Now;
            if (App.Offline && App.DocPath != null) f.Now = f.Now.AddMinutes(4);
            Status.Describe(f, r.Link, r.Http, last, "");
            using (Painter p = new Painter(App.Scale))
            using (Bitmap bmp = new Bitmap(p.Width, p.Measure(f)))
            {
                using (Graphics g = Graphics.FromImage(bmp)) { g.Clear(Painter.Bg); p.Paint(g, f); }
                bmp.Save(App.PngPath, ImageFormat.Png);
            }
        }
    }

    static class Status
    {
        // Says in the frame how far the document can be trusted.
        // "working" is what the widget itself is doing about it, such as starting the proxy.
        public static void Describe(Frame f, Link link, int http, DateTime? lastUpdate, string working)
        {
            string problem = "";
            if (link == Link.Down) problem = "Not updating: the local proxy isn't running.";
            else if (link == Link.Slow) problem = "Not updating: the local proxy isn't responding.";
            else if (link == Link.Denied) problem = "Not updating: this widget lost its connection. Right-click and choose Restart local proxy.";
            else if (link == Link.Failed && http >= 300) problem = "Not updating: the local proxy reported an error (HTTP " + http + ").";
            else if (link == Link.Failed) problem = "Not updating: this widget can't read the local proxy's answer.";

            f.Dimmed = problem != "" || working != "";
            f.BannerCalm = working != "";
            f.Banner = working != "" ? working : problem;
            if (f.Banner != "" && lastUpdate != null && working == "") f.Banner += " Last update " + Words.Age(lastUpdate, f.Now) + ".";
            f.Empty = working != "" ? "" : link == Link.Unknown ? "Connecting to the local proxy\u2026"
                : link == Link.Down ? "Right-click and choose Start local proxy."
                : link == Link.Ok ? "No accounts yet. Run \"cap accounts detect\" to add your Claude and Codex logins." : "";
        }
    }

    // Draws a dot instead of a tick beside the chosen one of several.
    sealed class MenuRenderer : ToolStripProfessionalRenderer
    {
        protected override void OnRenderItemCheck(ToolStripItemImageRenderEventArgs e)
        {
            if (e.Item.AccessibleRole != AccessibleRole.RadioButton) { base.OnRenderItemCheck(e); return; }
            float d = e.ImageRectangle.Height * 0.4f;
            e.Graphics.SmoothingMode = SmoothingMode.AntiAlias;
            e.Graphics.FillEllipse(e.Item.Enabled ? SystemBrushes.MenuText : SystemBrushes.GrayText,
                e.ImageRectangle.X + (e.ImageRectangle.Width - d) / 2, e.ImageRectangle.Y + (e.ImageRectangle.Height - d) / 2, d, d);
        }
    }

    // ---- The window ------------------------------------------------------------------------------

    sealed class WidgetForm : Form
    {
        sealed class Job { public string Method, Path, Body, Failure; }

        readonly Settings settings = Settings.Load();
        readonly CapClient client = new CapClient();
        readonly Timer timer = new Timer();
        readonly Queue<Job> waiting = new Queue<Job>();
        readonly NotifyIcon tray = new NotifyIcon();
        readonly ContextMenuStrip menu = new ContextMenuStrip();
        readonly ToolStripMenuItem miRefresh = new ToolStripMenuItem("Refresh now"), miDashboard = new ToolStripMenuItem("Open dashboard"),
            miProxy = new ToolStripMenuItem("Start local proxy"), miShow = new ToolStripMenuItem("Hide widget"),
            miTop = new ToolStripMenuItem("Always on top"), miStartup = new ToolStripMenuItem("Start with Windows"), miExit = new ToolStripMenuItem("Exit");
        readonly List<ToolStripMenuItem> toolMenus = new List<ToolStripMenuItem>();
        Painter painter;
        float scale;

        // What cap last said, and how the connection is doing.
        Doc doc;
        string docText = "";
        DateTime? lastUpdate;
        Link link = Link.Unknown;
        int http, failures;
        bool busy;
        string working = "";                // "Starting the local proxy..." while that runs
        string notice = "";                 // a failed command, shown for 10 s
        DateTime noticeUntil, lastRefresh = DateTime.MinValue, lastDraw = DateTime.MinValue;

        bool shownBefore, dragging, wasInFront;
        Point? grab;                        // cursor position inside the window while the button is down
        DateTime deactivated = DateTime.MinValue;
        IntPtr trayIcon = IntPtr.Zero;
        string trayKey = "";

        public WidgetForm()
        {
            Text = "AI usage";
            AccessibleName = "AI usage";
            AccessibleRole = AccessibleRole.Window;
            FormBorderStyle = FormBorderStyle.None;
            AutoScaleMode = AutoScaleMode.None;
            ShowInTaskbar = false;
            StartPosition = FormStartPosition.Manual;
            BackColor = Painter.Bg;
            TopMost = settings.TopMost;
            KeyPreview = true;
            SetStyle(ControlStyles.OptimizedDoubleBuffer | ControlStyles.AllPaintingInWmPaint | ControlStyles.UserPaint, true);
            BuildMenu();
            ContextMenuStrip = menu;

            doc = Cache.Load();
            lastUpdate = doc == null ? null : doc.Now;
            if (settings.X != null) Location = new Point(settings.X.Value, settings.Y.Value);   // picks the monitor whose DPI applies
            IntPtr created = Handle;        // needed now: replies arrive through it, and it knows the DPI
            SetScale(DeviceDpi / 96f);

            tray.ContextMenuStrip = menu;
            // Pressing the tray icon takes focus from the widget, so "was it in front?" is decided at press time.
            Deactivate += delegate { deactivated = DateTime.UtcNow; };
            tray.MouseDown += delegate { wasInFront = ActiveForm == this || (DateTime.UtcNow - deactivated).TotalMilliseconds < 300; };
            tray.MouseClick += delegate(object s, MouseEventArgs e) { if (e.Button == MouseButtons.Left) TrayClick(); };
            Redraw();
            tray.Visible = true;

            timer.Tick += delegate { Poll(); };
        }

        // WS_EX_TOOLWINDOW: absent from Alt+Tab and the taskbar.
        protected override CreateParams CreateParams { get { CreateParams p = base.CreateParams; p.ExStyle |= 0x80; return p; } }

        // Appearing at login must not take the keyboard from whatever the user is typing in.
        protected override bool ShowWithoutActivation { get { return !shownBefore; } }

        protected override void OnHandleCreated(EventArgs e)
        {
            base.OnHandleCreated(e);
            int round = 2, border = 0x003F3838;   // rounded corners and border colour, Windows 11 only
            try
            {
                Native.DwmSetWindowAttribute(Handle, 33, ref round, 4);
                Native.DwmSetWindowAttribute(Handle, 34, ref border, 4);
            }
            catch (DllNotFoundException) { }
        }

        protected override void OnShown(EventArgs e)
        {
            base.OnShown(e);
            shownBefore = true;
            Update();                   // the cached document is on screen before anything else happens
            StartCapIfNeeded();
        }

        protected override void OnFormClosed(FormClosedEventArgs e)
        {
            timer.Stop();
            tray.Visible = false;
            Cache.Save(null, true);
            base.OnFormClosed(e);
        }

        protected override void Dispose(bool disposing)
        {
            if (disposing) { timer.Dispose(); tray.Dispose(); menu.Dispose(); painter.Dispose(); }
            if (trayIcon != IntPtr.Zero) { Native.DestroyIcon(trayIcon); trayIcon = IntPtr.Zero; }
            base.Dispose(disposing);
        }

        // ---- size and position

        void SetScale(float s)
        {
            if (painter != null) { if (s == scale) return; painter.Dispose(); }
            scale = s;
            painter = new Painter(s);
        }

        protected override void OnDpiChanged(DpiChangedEventArgs e)
        {
            e.Cancel = true;            // WinForms would scale the window itself; Place sizes it from the new fonts
            base.OnDpiChanged(e);
            float ratio = e.DeviceDpiNew / 96f / scale;
            SetScale(e.DeviceDpiNew / 96f);
            if (grab != null) grab = new Point((int)(grab.Value.X * ratio), (int)(grab.Value.Y * ratio));
            Redraw();
        }

        protected override void WndProc(ref Message m)
        {
            base.WndProc(ref m);
            if (m.Msg == 0x007E && IsHandleCreated) Post(Redraw);   // WM_DISPLAYCHANGE: monitors came or went
        }

        // The user's own spot when it is on a screen, else the bottom right corner. Moves up as far as
        // needed to stay above the taskbar, and back down when the content shrinks again.
        void Place(int width, int height)
        {
            Point p = Point.Empty;
            Rectangle area = Rectangle.Empty;
            if (settings.X != null)
            {
                p = new Point(settings.X.Value, settings.Y.Value);
                foreach (Screen s in Screen.AllScreens) if (s.WorkingArea.Contains(p)) area = s.WorkingArea;
            }
            if (area.IsEmpty)
            {
                area = Screen.PrimaryScreen.WorkingArea;
                int m = (int)(16 * scale);
                p = new Point(area.Right - width - m, area.Bottom - height - m);
            }
            if (p.Y + height > area.Bottom) p.Y = Math.Max(area.Top, area.Bottom - height);
            Rectangle want = new Rectangle(p.X, p.Y, width, height);
            if (dragging) want.Location = Location;
            if (Bounds != want) Bounds = want;
        }

        // ---- drawing

        Frame CurrentFrame()
        {
            Frame f = new Frame();
            f.Doc = doc;
            Status.Describe(f, link, http, lastUpdate, working);
            if (notice != "") { f.Banner = notice; f.BannerCalm = false; f.Empty = ""; }
            return f;
        }

        void Redraw()
        {
            lastDraw = DateTime.UtcNow;
            UpdateTray();
            if (shownBefore && !Visible) return;   // laid out again when it is shown
            Place(painter.Width, painter.Measure(CurrentFrame()));
            Invalidate();
        }

        protected override void OnPaint(PaintEventArgs e)
        {
            try { painter.Paint(e.Graphics, CurrentFrame()); }
            catch (Exception x) { Log.Write("paint: " + x.Message); }
        }

        void UpdateTray()
        {
            bool live = working == "" && (link == Link.Ok || link == Link.Unknown);
            Account worst = null;
            if (doc != null)
                foreach (Account a in doc.Accounts)
                    if (a.Percent != null && (worst == null || a.Percent > worst.Percent)) worst = a;
            double p = worst == null ? 0 : Math.Round(worst.Percent.Value);
            Color c = !live ? Painter.StaleColor : worst == null ? Painter.Normal : Painter.SeverityColor(worst.Severity);
            int size = Math.Max(16, (int)(16 * scale));
            string key = size + "/" + p + "/" + c.ToArgb();
            if (key != trayKey)
            {
                trayKey = key;
                IntPtr old = trayIcon;
                using (Bitmap bmp = Painter.Ring(size, p, c)) trayIcon = bmp.GetHicon();
                tray.Icon = Icon.FromHandle(trayIcon);
                if (old != IntPtr.Zero) Native.DestroyIcon(old);
            }
            string tip = Words.Tooltip(doc, live ? "" : working != "" ? working : "Not updating");
            if (tray.Text != tip) { tray.Text = tip; AccessibleDescription = tip; }
        }

        // ---- requests: one at a time, all decisions on the UI thread

        void Post(Action a)
        {
            try { if (IsHandleCreated && !IsDisposed) BeginInvoke(a); }
            catch (InvalidOperationException) { }   // closing
        }

        public void ShowFromOutside() { Post(ShowWidget); }
        public void ExitFromOutside() { Post(Close); }

        void Poll()
        {
            if (busy) return;
            Send(new Job { Method = "GET", Path = "/api/status" });
        }

        void Send(Job job)
        {
            if (busy) { waiting.Enqueue(job); return; }
            busy = true;
            timer.Stop();
            ThreadPool.QueueUserWorkItem(delegate
            {
                Reply r = client.Send(job.Method, job.Path, job.Body);
                if (r.Doc != null) Cache.Save(r.Text, false);
                Post(delegate { Finish(job, r); });
            });
        }

        void Finish(Job job, Reply r)
        {
            busy = false;
            bool changed = false, command = job.Method == "POST";
            if (r.Doc != null)
            {
                string t = Cache.WithoutClock(r.Text);
                changed = t != docText || link != Link.Ok;
                if (link != Link.Ok) Log.Write("connected to cap");
                doc = r.Doc; docText = t; lastUpdate = DateTime.UtcNow; link = Link.Ok; failures = 0;
            }
            else if (command)
            {
                // The poll that follows decides whether cap is gone; this only failed one command.
                Log.Write(job.Path + " failed: " + r.Error);
                if (job.Failure != null) { Notify(job.Failure); changed = true; }
            }
            else if (++failures > 1 || link == Link.Unknown)   // a restart of cap takes about a second: ask twice before saying so
            {
                changed = link != r.Link;
                if (changed) Log.Write("no status from cap: " + r.Error);
                link = r.Link; http = r.Http;
            }
            if (notice != "" && DateTime.UtcNow > noticeUntil) { notice = ""; changed = true; }
            if (changed || (DateTime.UtcNow - lastDraw).TotalSeconds >= 30) Redraw();   // countdowns and ages

            if (waiting.Count > 0) Send(waiting.Dequeue());
            else if (command) Poll();
            else Wait();
        }

        void Wait()
        {
            timer.Interval = failures == 1 ? 1000 : Visible ? 3000 : 30000;
            timer.Start();
        }

        void Notify(string text) { notice = text; noticeUntil = DateTime.UtcNow.AddSeconds(10); }

        bool Unreachable { get { return link == Link.Down || link == Link.Slow; } }

        void RefreshNow()
        {
            if (link != Link.Ok) { Poll(); return; }
            if ((DateTime.UtcNow - lastRefresh).TotalSeconds < 3) return;   // double-clicking twice asks once
            lastRefresh = DateTime.UtcNow;
            Send(new Job { Method = "POST", Path = "/api/refresh" });
        }

        void ChooseAccount(string tool, string id)
        {
            Dictionary<string, object> current = new Dictionary<string, object>(), body = new Dictionary<string, object>();
            current[tool] = id;
            body["current"] = current;
            Send(new Job { Method = "POST", Path = "/api/routing", Body = new JavaScriptSerializer().Serialize(body), Failure = "Couldn't switch accounts." });
        }

        // At launch only. Later restarts are the user's call (a menu item), because an installer may have
        // stopped cap for a moment; the marker says it was stopped on purpose.
        void StartCapIfNeeded()
        {
            busy = true;
            ThreadPool.QueueUserWorkItem(delegate
            {
                bool up = client.Healthy(), stopped = File.Exists(Path.Combine(App.Home, "data", "stopped"));
                Post(delegate
                {
                    busy = false;
                    if (!up && !stopped) { RunProxy("start"); return; }
                    if (!up) { link = Link.Down; Redraw(); }
                    Poll();
                });
            });
        }

        void RunProxy(string command)   // start | restart
        {
            if (working != "") return;
            working = command == "start" ? "Starting the local proxy\u2026" : "Restarting the local proxy\u2026";
            notice = "";
            Redraw();
            ThreadPool.QueueUserWorkItem(delegate
            {
                string error = CapClient.RunCap(command);
                Log.Write("ran cap " + command + (error == "" ? "" : ": " + error));
                Post(delegate
                {
                    working = "";
                    if (error != "") Notify(File.Exists(App.CapExe) ? "Couldn't " + command + " the local proxy." : "The local proxy isn't installed. Run its installer again.");
                    Redraw();
                    Poll();
                });
            });
        }

        void OpenDashboard()
        {
            ThreadPool.QueueUserWorkItem(delegate
            {
                string error = CapClient.RunCap("ui");
                if (error == "") return;
                Log.Write("cap ui: " + error);
                Post(delegate { Notify("Couldn't open the dashboard."); Redraw(); });
            });
        }

        // ---- menu

        void BuildMenu()
        {
            ToolStripManager.Renderer = new MenuRenderer();   // submenus use it too
            menu.Items.AddRange(new ToolStripItem[] { miRefresh, miDashboard, miProxy, new ToolStripSeparator(), miShow, miTop, miStartup, new ToolStripSeparator(), miExit });
            miRefresh.Click += delegate { RefreshNow(); };
            miDashboard.Click += delegate { OpenDashboard(); };
            miProxy.Click += delegate { RunProxy(link == Link.Down ? "start" : "restart"); };
            miShow.Click += delegate { if (Visible) Hide(); else ShowWidget(); };
            miTop.Click += delegate { TopMost = !TopMost; settings.TopMost = TopMost; settings.Save(); };
            miStartup.Click += delegate
            {
                try { Shortcuts.StartsWithWindows = !Shortcuts.StartsWithWindows; }
                catch (Exception e) { Log.Write("startup shortcut: " + e.Message); }
            };
            miExit.Click += delegate { Close(); };
            menu.Opening += delegate { PrepareMenu(); };
        }

        void PrepareMenu()
        {
            miRefresh.Enabled = miDashboard.Enabled = !Unreachable && working == "";
            miProxy.Visible = working != "" || (link != Link.Ok && link != Link.Unknown);
            miProxy.Enabled = working == "";
            miProxy.Text = link == Link.Down ? "Start local proxy" : "Restart local proxy";
            miShow.Text = Visible ? "Hide widget" : "Show widget";
            miTop.Checked = TopMost;
            miStartup.Checked = Shortcuts.StartsWithWindows;

            foreach (ToolStripMenuItem old in toolMenus) { menu.Items.Remove(old); old.Dispose(); }
            toolMenus.Clear();
            if (doc == null) return;
            List<string> tools = new List<string>();
            foreach (Account a in doc.Accounts) if (a.Kind == "plan" && a.Tool != "" && !tools.Contains(a.Tool)) tools.Add(a.Tool);
            foreach (string t in tools)
            {
                string tool = t, command = t;
                foreach (Route r in doc.Routes) if (r.Tool == t && r.Command != "") command = r.Command;
                ToolStripMenuItem sub = new ToolStripMenuItem(("New " + command + " sessions use").Replace("&", "&&"));
                foreach (Account a in doc.Accounts)
                {
                    if (a.Kind != "plan" || a.Tool != t) continue;
                    string id = a.Id;
                    bool current = a.Current;
                    ToolStripMenuItem item = new ToolStripMenuItem(a.Name.Replace("&", "&&"));
                    item.Checked = current;
                    item.AccessibleRole = AccessibleRole.RadioButton;   // MenuRenderer draws a dot for these
                    item.Click += delegate { if (!current) ChooseAccount(tool, id); };
                    sub.DropDownItems.Add(item);
                }
                if (sub.DropDownItems.Count < 2) { sub.Dispose(); continue; }
                sub.Enabled = link == Link.Ok && working == "";
                menu.Items.Insert(menu.Items.IndexOf(miProxy) + 1 + toolMenus.Count, sub);
                toolMenus.Add(sub);
            }
        }

        // ---- showing, hiding, mouse and keyboard

        void ShowWidget()
        {
            Show();
            if (WindowState == FormWindowState.Minimized) WindowState = FormWindowState.Normal;
            Redraw();
            if (!TopMost) { TopMost = true; TopMost = false; }   // above other windows without pinning it there
            Activate();
            Poll();
        }

        // Hidden: show. In front (pinned, or active until this click): hide. Buried: bring to the front.
        void TrayClick()
        {
            if (Visible && (TopMost || wasInFront)) Hide(); else ShowWidget();
        }

        protected override void OnKeyDown(KeyEventArgs e)
        {
            if (e.KeyCode == Keys.Escape) { e.Handled = true; Hide(); }
            base.OnKeyDown(e);
        }

        protected override void OnMouseDown(MouseEventArgs e)
        {
            if (e.Button == MouseButtons.Left) grab = e.Location;
            base.OnMouseDown(e);
        }

        protected override void OnMouseMove(MouseEventArgs e)
        {
            if (grab != null && e.Button == MouseButtons.Left)
            {
                Size slack = SystemInformation.DragSize;   // a double-click with a shaky hand is not a drag
                if (Math.Abs(e.X - grab.Value.X) > slack.Width || Math.Abs(e.Y - grab.Value.Y) > slack.Height) dragging = true;
                if (dragging) Location = new Point(Cursor.Position.X - grab.Value.X, Cursor.Position.Y - grab.Value.Y);
            }
            base.OnMouseMove(e);
        }

        protected override void OnMouseUp(MouseEventArgs e)
        {
            bool moved = dragging;
            grab = null; dragging = false;
            if (moved) { settings.X = Left; settings.Y = Top; settings.Save(); Redraw(); }
            base.OnMouseUp(e);
        }

        protected override void OnMouseCaptureChanged(EventArgs e)
        {
            if (MouseButtons != MouseButtons.Left) { grab = null; dragging = false; }
            base.OnMouseCaptureChanged(e);
        }

        protected override void OnDoubleClick(EventArgs e) { RefreshNow(); base.OnDoubleClick(e); }
    }
}
