using System.Text.RegularExpressions;

namespace FluxArena.Tests;

/// <summary>The code of docs/unity.md compiles: each of its C# blocks is here, line for line, and Guide.cs is built with the tests.</summary>
public class GuideTests
{
    [Fact]
    public void TheGuidesCodeIsCompiled()
    {
        static string Lines(string s) => Regex.Replace(s, @"\n\s*", "\n").Trim();
        var root = PackageTests.Repository();
        var compiled = Lines(File.ReadAllText(Path.Combine(root, "sdk/unity-tests/Tests/Guide.cs")));
        var blocks = Regex.Matches(File.ReadAllText(Path.Combine(root, "docs/unity.md")), "```csharp\n(.*?)```", RegexOptions.Singleline);
        Assert.True(blocks.Count >= 5, "the guide's blocks are not found");
        foreach (Match b in blocks)
        {
            foreach (var part in b.Groups[1].Value.Split("// ...")) Assert.Contains(Lines(part), compiled);
        }
    }
}
