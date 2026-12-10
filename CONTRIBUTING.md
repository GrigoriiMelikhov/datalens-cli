# Notice to external contributors

## General info

Hello! In order for us (YANDEX LLC) to accept patches and other contributions from you, you will have to adopt our Yandex Contributor License Agreement (the "**CLA**"). The current version of the CLA can be found here https://yandex.ru/legal/cla/?lang=en

By adopting the CLA, you state the following:

- You obviously wish and are willingly licensing your contributions to us for our open source projects under the terms of the CLA,
- You have read the terms and conditions of the CLA and agree with them in full,
- You are legally able to provide and license your contributions as stated,
- We may use your contributions for our open source projects and for any other our project too,
- We rely on your assurances concerning the rights of third parties in relation to your contributions.

If you agree with these principles, please read and adopt our CLA. By providing us your contributions, you hereby declare that you have already read and adopt our CLA, and we may freely merge your contributions with our corresponding open source project and use it in further in accordance with terms and conditions of the CLA.

## Provide contributions

If you have already adopted terms and conditions of the CLA, you are able to provide your contributions. When you submit your pull request, please add the following information into it:

```
I hereby agree to the terms of the CLA available at: [link].
```

Replace the bracketed text as follows:

- [link] is the link to the current version of the CLA: https://yandex.ru/legal/cla/?lang=en.

It is enough to provide us such notification once.

## Commits and pull request titles

Use [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) for new commits and PR titles. We squash each PR into one commit on `main`, so choose a title that describes the whole change.

Start with a type and a short description, such as `fix: preserve the active profile`. For a new feature, use `feat` and optionally name the affected area, as in `feat(rpc): read arguments from stdin`. Other accepted types are `build`, `chore`, `ci`, `docs`, `perf`, `refactor`, `revert`, `style`, and `test`.

For a breaking change, add `!` before the colon, as in `feat(rpc)!: remove the --args flag`, and explain how users can migrate in the PR description. The PR title becomes the squash commit subject, and the [draft release workflow](README.md#release-builds) uses it to calculate the next stable version. A `BREAKING CHANGE` footer alone does not mark the release as breaking.

## Other questions

If you have any questions, please mail us at datalens-opensource@yandex-team.ru.
