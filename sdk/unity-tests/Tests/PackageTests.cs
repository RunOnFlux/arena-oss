using System.Runtime.CompilerServices;
using System.Text.RegularExpressions;

namespace FluxArena.Tests;

/// <summary>What Unity's package manager needs of ../unity, by its documentation (docs/unity.md has the links).</summary>
public class PackageTests
{
    internal static string Repository([CallerFilePath] string here = "") => Path.GetFullPath(Path.Combine(Path.GetDirectoryName(here)!, "../../.."));

    private static readonly string Package = Path.Combine(Repository(), "sdk/unity");

    private static JsonValue Manifest => JsonValue.Parse(File.ReadAllText(Path.Combine(Package, "package.json")));

    /// <summary>
    /// A package from Git cannot be written to, so Unity makes no .meta file in it and leaves out each file and folder that has
    /// none. It looks at no folder whose name ends in ~.
    /// </summary>
    [Fact]
    public void EachFileAndFolderHasAMetaFileWithAGuidOfItsOwn()
    {
        var all = Directory.EnumerateFileSystemEntries(Package, "*", SearchOption.AllDirectories)
            .Where(p => !Path.GetRelativePath(Package, p).Split('/').Any(part => part.EndsWith('~'))).ToList();
        var assets = all.Where(p => !p.EndsWith(".meta")).ToList();
        Assert.True(assets.Count > 15, "the package is not found");
        Assert.Equal(assets.Select(a => a + ".meta").Order(StringComparer.Ordinal), all.Where(p => p.EndsWith(".meta")).Order(StringComparer.Ordinal));
        var guids = assets.Select(a =>
        {
            var m = Regex.Match(File.ReadAllText(a + ".meta"), "^fileFormatVersion: 2\nguid: ([0-9a-f]{32})\n(folderAsset: yes\n)?$");
            Assert.True(m.Success, a + ".meta");
            Assert.Equal(Directory.Exists(a), m.Groups[2].Success);
            return m.Groups[1].Value;
        }).ToList();
        Assert.Equal(guids.Count, guids.Distinct().Count());
    }

    [Fact]
    public void ThePackageHasTheReleasesVersionAndItsSampleIsThere()
    {
        var newest = Regex.Match(File.ReadAllText(Path.Combine(Repository(), "CHANGELOG.md")), @"^## v(\d+\.\d+\.\d+)", RegexOptions.Multiline).Groups[1].Value;
        Assert.Equal(newest, Manifest["version"].Text);
        Assert.Equal("6000.3", Manifest["unity"].Text);
        Assert.False(Manifest["dependencies"].Exists);
        var sample = Assert.Single(Manifest["samples"].Items);
        Assert.True(File.Exists(Path.Combine(Package, sample["path"].Text!, "CoinsSample.cs")));
    }

    /// <summary>The owner's condition (arena plan P2.5-unity): nobody has tried it in Unity, and every place that offers it says so.</summary>
    [Theory]
    [InlineData("sdk/unity/README.md")]
    [InlineData("sdk/unity/package.json")]
    [InlineData("docs/unity.md")]
    [InlineData("CHANGELOG.md")]
    public void ThePreviewSaysWhatIsUnproven(string file)
    {
        var text = Regex.Replace(File.ReadAllText(Path.Combine(Repository(), file)), @"[\s*]+", " ");
        Assert.Contains("preview", text, StringComparison.OrdinalIgnoreCase);
        Assert.Contains("not been tried inside Unity", text);
        Assert.Contains("Phones, IL2CPP and WebGL are unproven", text);
        Assert.Contains("TLS 1.3", text);
    }
}
